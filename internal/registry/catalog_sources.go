package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	embeddedCatalogSource = "embed"
	// defaultCatalogFetchTimeout bounds each remote catalog metadata GET
	// (including headers and body read) so a stalled mirror fails over cleanly.
	defaultCatalogFetchTimeout = 30 * time.Second
)

type catalogProxyContextKey struct{}

func withCatalogProxyURL(ctx context.Context, proxyURL string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, catalogProxyContextKey{}, strings.TrimSpace(proxyURL))
}

func catalogProxyURLFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	proxyURL, ok := ctx.Value(catalogProxyContextKey{}).(string)
	return proxyURL, ok
}

func isRemoteCatalogSource(source string) bool {
	return source != "disabled" && source != embeddedCatalogSource && !filepath.IsAbs(source)
}

// catalogUpdater serializes source changes with publication, not network I/O.
// Cancellation saves work; the generation check also protects against readers
// that finish after cancellation (including local file reads).
type catalogUpdater struct {
	mu                  sync.Mutex
	source              string
	proxyURL            string
	generation          uint64
	requestSeq          uint64
	publishedSeq        uint64
	cancel              context.CancelFunc
	ctx                 context.Context
	parentDone          <-chan struct{}
	fetch               func(context.Context, string) ([]byte, error)
	fetchWithSource     func(context.Context, string) ([]byte, string, error)
	publish             func([]byte) ([]string, error)
	activePublishSource string // read inside publish while u.mu is held
}

func (u *catalogUpdater) fetchCatalog(ctx context.Context, source string) ([]byte, string, error) {
	if u.fetchWithSource != nil {
		return u.fetchWithSource(ctx, source)
	}
	data, err := u.fetch(ctx, source)
	return data, source, err
}

func (u *catalogUpdater) configure(ctx context.Context, source string) {
	u.configureWithProxy(ctx, source, "")
}

func (u *catalogUpdater) configureWithProxy(ctx context.Context, source, proxyURL string) {
	proxyKey := ""
	if isRemoteCatalogSource(source) {
		proxyKey = strings.TrimSpace(proxyURL)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.cancel != nil && u.source == source && u.proxyURL == proxyKey && u.parentDone == ctx.Done() && u.ctx.Err() == nil {
		return
	}
	if u.cancel != nil {
		u.cancel()
	}
	u.generation++
	u.publishedSeq = 0
	u.source = source
	u.proxyURL = proxyKey
	refreshCtx, cancel := context.WithCancel(ctx)
	u.cancel = cancel
	u.ctx = refreshCtx
	u.parentDone = ctx.Done()
	if source == "disabled" {
		return
	}
	generation := u.generation
	fetchCtx := refreshCtx
	if isRemoteCatalogSource(source) {
		fetchCtx = withCatalogProxyURL(refreshCtx, proxyKey)
	}
	go func() {
		u.refresh(fetchCtx, source, generation)
		if source == embeddedCatalogSource {
			return
		}
		ticker := time.NewTicker(ModelsRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-refreshCtx.Done():
				return
			case <-ticker.C:
				u.refresh(fetchCtx, source, generation)
			}
		}
	}()
}

// CatalogSourceStatus reports the outcome of refreshing a single model catalog.
type CatalogSourceStatus struct {
	Source           string   `json:"source"`
	Refreshed        bool     `json:"refreshed"`
	Skipped          bool     `json:"skipped,omitempty"`
	ChangedProviders []string `json:"changed_providers,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// CatalogRefreshResult reports the outcome of an on-demand model catalog refresh.
type CatalogRefreshResult struct {
	Catalog          string                         `json:"catalog"`
	CodexCatalog     string                         `json:"codex_catalog"`
	DevinCatalog     string                         `json:"devin_catalog"`
	Sources          CatalogSources                 `json:"sources"`
	Catalogs         map[string]CatalogSourceStatus `json:"catalogs"`
	ChangedProviders []string                       `json:"changed_providers"`
}

// publishCatalogLocked publishes data while u.mu is held, exposing source to
// the publish callback without requiring it to reacquire u.mu.
func (u *catalogUpdater) publishCatalogLocked(data []byte, source string) ([]string, error) {
	u.activePublishSource = source
	defer func() { u.activePublishSource = "" }()
	return u.publish(data)
}

func (u *catalogUpdater) refresh(ctx context.Context, source string, generation uint64) {
	u.mu.Lock()
	u.requestSeq++
	seq := u.requestSeq
	u.mu.Unlock()

	data, _, errFetch := u.fetchCatalog(ctx, source)
	if errFetch != nil {
		if ctx.Err() == nil {
			log.Warn("model catalog refresh failed; keeping last valid catalog")
		}
		return
	}
	u.mu.Lock()
	if generation != u.generation || seq <= u.publishedSeq || ctx.Err() != nil {
		u.mu.Unlock()
		return
	}
	changed, errPublish := u.publishCatalogLocked(data, source)
	if errPublish == nil {
		u.publishedSeq = seq
	}
	u.mu.Unlock()
	if errPublish != nil {
		log.Warn("model catalog rejected; keeping last valid catalog")
		return
	}
	notifyModelRefresh(changed)
}

func (u *catalogUpdater) refreshOnDemand(ctx context.Context, fallbackSource string, defaultURLs []string) (CatalogSourceStatus, error) {
	return u.refreshOnDemandWithProxy(ctx, fallbackSource, "", defaultURLs)
}

func (u *catalogUpdater) refreshOnDemandWithProxy(ctx context.Context, fallbackSource, fallbackProxyURL string, defaultURLs []string) (CatalogSourceStatus, error) {
	u.mu.Lock()
	source := u.source
	proxyURL := u.proxyURL
	updaterActive := u.cancel != nil && u.ctx != nil && u.ctx.Err() == nil
	if !updaterActive {
		if u.ctx != nil || source == "" {
			source = fallbackSource
		}
		proxyURL = fallbackProxyURL
	}
	generation := u.generation
	var watchCtx context.Context
	if updaterActive {
		watchCtx = u.ctx
	}

	displaySource := source
	if displaySource == "" && len(defaultURLs) > 0 {
		displaySource = defaultURLs[0]
	}
	if source == "disabled" || source == embeddedCatalogSource {
		u.mu.Unlock()
		return CatalogSourceStatus{
			Source:  displaySource,
			Skipped: true,
		}, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		u.mu.Unlock()
		return CatalogSourceStatus{
			Source: displaySource,
			Error:  errCtx.Error(),
		}, errCtx
	}
	u.requestSeq++
	seq := u.requestSeq
	u.mu.Unlock()

	fetchCtx := ctx
	if watchCtx != nil {
		var cancelFetch context.CancelFunc
		fetchCtx, cancelFetch = context.WithCancel(ctx)
		stopWatch := context.AfterFunc(watchCtx, cancelFetch)
		defer func() {
			stopWatch()
			cancelFetch()
		}()
	}
	fetchCtx = withCatalogProxyURL(fetchCtx, proxyURL)

	data, resolvedSource, errFetch := u.fetchCatalog(fetchCtx, source)
	if resolvedSource != "" {
		displaySource = resolvedSource
	}
	if errFetch != nil {
		if fetchCtx.Err() == nil {
			log.Warn("model catalog refresh failed; keeping last valid catalog")
		}
		return CatalogSourceStatus{
			Source: displaySource,
			Error:  errFetch.Error(),
		}, errFetch
	}

	u.mu.Lock()
	if generation != u.generation {
		u.mu.Unlock()
		errStale := fmt.Errorf("model catalog source changed during refresh")
		return CatalogSourceStatus{
			Source: displaySource,
			Error:  errStale.Error(),
		}, errStale
	}
	if errCtx := fetchCtx.Err(); errCtx != nil {
		u.mu.Unlock()
		return CatalogSourceStatus{
			Source: displaySource,
			Error:  errCtx.Error(),
		}, errCtx
	}
	if seq <= u.publishedSeq {
		u.mu.Unlock()
		return CatalogSourceStatus{
			Source:    displaySource,
			Refreshed: true,
		}, nil
	}
	changed, errPublish := u.publishCatalogLocked(data, source)
	if errPublish == nil {
		u.publishedSeq = seq
	}
	u.mu.Unlock()
	if errPublish != nil {
		log.Warn("model catalog rejected; keeping last valid catalog")
		return CatalogSourceStatus{
			Source: displaySource,
			Error:  errPublish.Error(),
		}, errPublish
	}
	notifyModelRefresh(changed)
	return CatalogSourceStatus{
		Source:           displaySource,
		Refreshed:        true,
		ChangedProviders: changed,
	}, nil
}

func readCatalogSource(ctx context.Context, source string) ([]byte, error) {
	var reader io.ReadCloser
	if filepath.IsAbs(source) {
		file, errOpen := os.Open(source)
		if errOpen != nil {
			return nil, errOpen
		}
		reader = file
	} else {
		if ctx == nil {
			ctx = context.Background()
		}
		client, closeTransport, errClient := catalogHTTPClient(resolveCatalogProxyURLForContext(ctx))
		if errClient != nil {
			return nil, errClient
		}
		if closeTransport != nil {
			defer closeTransport()
		}
		attemptCtx, cancel := context.WithTimeout(ctx, currentCatalogFetchTimeout())
		defer cancel()

		req, errRequest := http.NewRequestWithContext(attemptCtx, http.MethodGet, source, nil)
		if errRequest != nil {
			return nil, errRequest
		}
		resp, errDo := client.Do(req)
		if errDo != nil {
			return nil, errDo
		}
		reader = resp.Body
		if resp.StatusCode != http.StatusOK {
			if errClose := reader.Close(); errClose != nil {
				log.Debug("catalog response close failed")
			}
			return nil, fmt.Errorf("catalog HTTP status %d", resp.StatusCode)
		}
	}
	defer func() {
		if errClose := reader.Close(); errClose != nil {
			log.Debug("catalog reader close failed")
		}
	}()
	data, errRead := io.ReadAll(io.LimitReader(reader, maxCodexClientModelsSize+1))
	if errRead != nil {
		return nil, errRead
	}
	if len(data) > maxCodexClientModelsSize {
		return nil, fmt.Errorf("catalog exceeds size limit")
	}
	return data, nil
}

func catalogFetcherWithSource(embedded []byte, urls []string, validate func([]byte) error) func(context.Context, string) ([]byte, string, error) {
	return func(ctx context.Context, source string) ([]byte, string, error) {
		if source == embeddedCatalogSource {
			return embedded, embeddedCatalogSource, nil
		}
		sources := urls
		if source != "" {
			sources = []string{source}
		}
		for _, candidate := range sources {
			data, errRead := readCatalogSource(ctx, candidate)
			if errRead == nil && validate(data) == nil {
				return data, candidate, nil
			}
			if ctx != nil && ctx.Err() != nil {
				break
			}
		}
		var fallbackCandidate string
		if len(sources) > 0 {
			fallbackCandidate = sources[0]
		}
		return nil, fallbackCandidate, fmt.Errorf("no valid model catalog source")
	}
}

func catalogFetcher(embedded []byte, urls []string, validate func([]byte) error) func(context.Context, string) ([]byte, error) {
	fetchWithSource := catalogFetcherWithSource(embedded, urls, validate)
	return func(ctx context.Context, source string) ([]byte, error) {
		data, _, err := fetchWithSource(ctx, source)
		return data, err
	}
}

func validateCatalogBytes(data []byte) error {
	var parsed staticModelsJSON
	if errUnmarshal := json.Unmarshal(data, &parsed); errUnmarshal != nil {
		return errUnmarshal
	}
	return validateModelsCatalog(&parsed)
}

func publishCatalogBytes(data []byte) ([]string, error) {
	return publishGeneralCatalogBytes(data, false)
}

func publishGeneralCatalogBytes(data []byte, keepPublishedModels bool) ([]string, error) {
	var parsed staticModelsJSON
	if errUnmarshal := json.Unmarshal(data, &parsed); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if errValidate := validateModelsCatalog(&parsed); errValidate != nil {
		return nil, errValidate
	}
	modelsCatalogStore.mu.Lock()
	old := modelsCatalogStore.data
	if len(parsed.Meta) == 0 && old != nil {
		parsed.Meta = old.Meta
	}
	published := &parsed
	if keepPublishedModels {
		published = mergeRemoteModelCatalog(old, published)
	}
	published.ApplyCodexEffortUpdates(modelsCatalogStore.codex)
	modelsCatalogStore.data = published
	modelsCatalogStore.mu.Unlock()
	return detectChangedProviders(old, published), nil
}

// mergeRemoteModelCatalog preserves previously published models missing from an
// incomplete default remote snapshot while letting incoming definitions update
// matching IDs.
func mergeRemoteModelCatalog(previous, incoming *staticModelsJSON) *staticModelsJSON {
	if previous == nil {
		return incoming
	}
	out := *incoming
	sections := []struct {
		previous []*ModelInfo
		target   *[]*ModelInfo
	}{
		{previous.Copilot, &out.Copilot},
		{previous.Claude, &out.Claude},
		{previous.Gemini, &out.Gemini},
		{previous.Vertex, &out.Vertex},
		{previous.AIStudio, &out.AIStudio},
		{previous.CodexFree, &out.CodexFree},
		{previous.CodexTeam, &out.CodexTeam},
		{previous.CodexPlus, &out.CodexPlus},
		{previous.CodexPro, &out.CodexPro},
		{previous.Kimi, &out.Kimi},
		{previous.Antigravity, &out.Antigravity},
		{previous.XAI, &out.XAI},
		{previous.Devin, &out.Devin},
		{previous.Meta, &out.Meta},
		{previous.GoogleUltra, &out.GoogleUltra},
	}
	for _, section := range sections {
		merged := cloneModelInfos(*section.target)
		seen := make(map[string]bool, len(merged))
		for _, model := range merged {
			if model != nil {
				seen[model.ID] = true
			}
		}
		for _, model := range section.previous {
			if model != nil && !seen[model.ID] {
				merged = append(merged, cloneModelInfo(model))
				seen[model.ID] = true
			}
		}
		*section.target = merged
	}
	return &out
}

func dynamicCatalogFetcherWithSource(embedded []byte, urls *[]string, validate func([]byte) error) func(context.Context, string) ([]byte, string, error) {
	return func(ctx context.Context, source string) ([]byte, string, error) {
		var currentURLs []string
		if urls != nil {
			currentURLs = *urls
		}
		return catalogFetcherWithSource(embedded, currentURLs, validate)(ctx, source)
	}
}

var generalCatalogUpdater = &catalogUpdater{
	fetchWithSource: dynamicCatalogFetcherWithSource(embeddedModelsJSON, &modelsURLs, validateCatalogBytes),
	publish:         publishCatalogBytes,
}

func init() {
	generalCatalogUpdater.publish = publishGeneralCatalogFromUpdater
}

// publishGeneralCatalogFromUpdater runs while generalCatalogUpdater.mu is held.
// Only an explicit catalog source may revoke previously published models;
// refreshes from the default remote (source == "") add and update only.
func publishGeneralCatalogFromUpdater(data []byte) ([]string, error) {
	return publishGeneralCatalogBytes(data, strings.TrimSpace(generalCatalogUpdater.activePublishSource) == "")
}

var codexCatalogUpdater = &catalogUpdater{
	fetchWithSource: dynamicCatalogFetcherWithSource(embeddedCodexClientModelsJSON, &codexClientModelsURLs, ValidateCodexClientModelsJSON),
	publish: func(data []byte) ([]string, error) {
		changed, errLoad := loadCodexClientModelsFromBytes(data, "catalog")
		if errLoad == nil && changed {
			return []string{"codex"}, nil
		}
		return nil, errLoad
	},
}
var devinCatalogUpdater = &catalogUpdater{
	fetchWithSource: dynamicCatalogFetcherWithSource(embeddedDevinModelsJSON, &devinModelsURLs, validateDevinCatalogBytes),
	publish: func(data []byte) ([]string, error) {
		changed, errLoad := loadDevinModelsFromBytes(data, "catalog")
		if errLoad == nil && changed {
			return []string{"devin"}, nil
		}
		return nil, errLoad
	},
}

var catalogRuntime struct {
	sync.Mutex
	ctx              context.Context
	local            bool
	sources          CatalogSources
	home             bool
	proxyProvider    func() string
	proxyProviderSeq uint64
	fetchTimeout     time.Duration
}

func currentCatalogFetchTimeout() time.Duration {
	catalogRuntime.Lock()
	timeout := catalogRuntime.fetchTimeout
	catalogRuntime.Unlock()
	if timeout > 0 {
		return timeout
	}
	return defaultCatalogFetchTimeout
}

func resolveCatalogProxyURL() string {
	catalogRuntime.Lock()
	active := catalogRuntime.ctx != nil && catalogRuntime.ctx.Err() == nil
	var provider func() string
	if active {
		provider = catalogRuntime.proxyProvider
	}
	catalogRuntime.Unlock()
	if provider != nil {
		return strings.TrimSpace(provider())
	}
	return ""
}

func resolveCatalogProxyURLForContext(ctx context.Context) string {
	if proxyURL, ok := catalogProxyURLFromContext(ctx); ok {
		return strings.TrimSpace(proxyURL)
	}
	return resolveCatalogProxyURL()
}

func catalogHTTPClient(proxyURL string) (*http.Client, func(), error) {
	transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
	if errBuild != nil {
		return nil, nil, fmt.Errorf("build catalog proxy transport (%s): %w", proxyutil.Redact(proxyURL), errBuild)
	}
	client := &http.Client{}
	if transport != nil {
		client.Transport = transport
		return client, transport.CloseIdleConnections, nil
	}
	return client, nil, nil
}

// SetLocalModelCatalogs sets the process default before the service starts.
// Explicit catalog sources still take precedence over this default.
func SetLocalModelCatalogs(local bool) {
	catalogRuntime.Lock()
	defer catalogRuntime.Unlock()
	catalogRuntime.local = local
}

// StartModelCatalogUpdaters binds process-wide readers to the service lifetime.
func StartModelCatalogUpdaters(ctx context.Context, sources CatalogSources, home bool) {
	StartModelCatalogUpdatersWithProxyProvider(ctx, sources, home, nil)
}

// StartModelCatalogUpdatersWithProxyProvider binds process-wide readers to the
// service lifetime and resolves the current proxy URL dynamically on each fetch.
func StartModelCatalogUpdatersWithProxyProvider(ctx context.Context, sources CatalogSources, home bool, proxyProvider func() string) {
	if ctx == nil {
		ctx = context.Background()
	}
	resolvedProxy := ""
	if proxyProvider != nil {
		resolvedProxy = strings.TrimSpace(proxyProvider())
	}
	catalogRuntime.Lock()
	defer catalogRuntime.Unlock()
	catalogRuntime.ctx = ctx
	catalogRuntime.sources = sources
	catalogRuntime.home = home
	catalogRuntime.proxyProvider = proxyProvider
	catalogRuntime.proxyProviderSeq++
	configureCatalogs(ctx, sources, catalogRuntime.local, home, resolvedProxy)
}

// UpdateModelCatalogSources updates an already-started process policy on reload.
// Updates before service startup or after shutdown do not start readers.
func UpdateModelCatalogSources(sources CatalogSources, home bool) {
	for {
		catalogRuntime.Lock()
		provider := catalogRuntime.proxyProvider
		seq := catalogRuntime.proxyProviderSeq
		catalogRuntime.Unlock()

		resolvedProxy := ""
		if provider != nil {
			resolvedProxy = strings.TrimSpace(provider())
		}

		catalogRuntime.Lock()
		if catalogRuntime.proxyProviderSeq != seq {
			catalogRuntime.Unlock()
			continue
		}
		catalogRuntime.sources = sources
		catalogRuntime.home = home
		if catalogRuntime.ctx != nil && catalogRuntime.ctx.Err() == nil {
			configureCatalogs(catalogRuntime.ctx, sources, catalogRuntime.local, home, resolvedProxy)
		}
		catalogRuntime.Unlock()
		return
	}
}

// RefreshModelCatalogs triggers an immediate on-demand refresh across all model catalog updaters.
func RefreshModelCatalogs(ctx context.Context) (CatalogRefreshResult, error) {
	catalogRuntime.Lock()
	sources := catalogRuntime.sources
	home := catalogRuntime.home
	catalogRuntime.Unlock()
	return RefreshModelCatalogsWithPolicy(ctx, sources, home)
}

// RefreshModelCatalogsWithPolicy triggers an immediate on-demand refresh using fallbackSources
// and fallbackHome when process-wide catalog updaters have not been started.
func RefreshModelCatalogsWithPolicy(ctx context.Context, fallbackSources CatalogSources, fallbackHome bool) (CatalogRefreshResult, error) {
	return RefreshModelCatalogsWithPolicyAndProxy(ctx, fallbackSources, fallbackHome, "")
}

// RefreshModelCatalogsWithPolicyAndProxy triggers an immediate on-demand refresh using
// fallbackSources, fallbackHome, and fallbackProxyURL when process-wide catalog updaters
// have not been started.
func RefreshModelCatalogsWithPolicyAndProxy(ctx context.Context, fallbackSources CatalogSources, fallbackHome bool, fallbackProxyURL string) (CatalogRefreshResult, error) {
	if errValidate := fallbackSources.Validate(); errValidate != nil {
		return CatalogRefreshResult{
			Catalogs:         map[string]CatalogSourceStatus{},
			ChangedProviders: []string{},
		}, errValidate
	}
	catalogRuntime.Lock()
	local := catalogRuntime.local
	runtimeActive := catalogRuntime.ctx != nil && catalogRuntime.ctx.Err() == nil
	var (
		provider func() string
		proxyURL string
	)
	if runtimeActive {
		fallbackSources = catalogRuntime.sources
		fallbackHome = catalogRuntime.home
		provider = catalogRuntime.proxyProvider
	} else {
		proxyURL = fallbackProxyURL
	}
	catalogRuntime.Unlock()
	if runtimeActive && provider != nil {
		proxyURL = provider()
	}

	effectiveFallback := effectiveCatalogSources(fallbackSources, local, fallbackHome)
	var (
		generalStatus CatalogSourceStatus
		codexStatus   CatalogSourceStatus
		devinStatus   CatalogSourceStatus
		errGeneral    error
		errCodex      error
		errDevin      error
		wg            sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		generalStatus, errGeneral = generalCatalogUpdater.refreshOnDemandWithProxy(ctx, effectiveFallback.Catalog, proxyURL, modelsURLs)
	}()
	go func() {
		defer wg.Done()
		codexStatus, errCodex = codexCatalogUpdater.refreshOnDemandWithProxy(ctx, effectiveFallback.CodexCatalog, proxyURL, codexClientModelsURLs)
	}()
	go func() {
		defer wg.Done()
		devinStatus, errDevin = devinCatalogUpdater.refreshOnDemandWithProxy(ctx, effectiveFallback.DevinCatalog, proxyURL, devinModelsURLs)
	}()
	wg.Wait()

	var changed []string
	changed = mergeProviderNames(changed, generalStatus.ChangedProviders)
	changed = mergeProviderNames(changed, codexStatus.ChangedProviders)
	changed = mergeProviderNames(changed, devinStatus.ChangedProviders)
	if changed == nil {
		changed = []string{}
	}

	result := CatalogRefreshResult{
		Catalog:      generalStatus.Source,
		CodexCatalog: codexStatus.Source,
		DevinCatalog: devinStatus.Source,
		Sources: CatalogSources{
			Catalog:      generalStatus.Source,
			CodexCatalog: codexStatus.Source,
			DevinCatalog: devinStatus.Source,
		},
		Catalogs: map[string]CatalogSourceStatus{
			"catalog":       generalStatus,
			"codex-catalog": codexStatus,
			"devin-catalog": devinStatus,
		},
		ChangedProviders: changed,
	}
	return result, errors.Join(errGeneral, errCodex, errDevin)
}

func configureCatalogs(ctx context.Context, sources CatalogSources, local, home bool, proxyURL string) {
	if errValidate := sources.Validate(); errValidate != nil {
		log.WithError(errValidate).Warn("invalid catalog sources")
		return
	}
	sources = effectiveCatalogSources(sources, local, home)
	generalCatalogUpdater.configureWithProxy(ctx, sources.Catalog, proxyURL)
	codexCatalogUpdater.configureWithProxy(ctx, sources.CodexCatalog, proxyURL)
	devinCatalogUpdater.configureWithProxy(ctx, sources.DevinCatalog, proxyURL)
}

func effectiveCatalogSources(sources CatalogSources, local, home bool) CatalogSources {
	selectSource := func(source string) string {
		if source == "" && local {
			return embeddedCatalogSource
		}
		return source
	}
	general := selectSource(sources.Catalog)
	devin := selectSource(sources.DevinCatalog)
	if home {
		general = "disabled"
		devin = "disabled"
	}
	return CatalogSources{Catalog: general, CodexCatalog: selectSource(sources.CodexCatalog), DevinCatalog: devin}
}

func validateDevinCatalogBytes(data []byte) error {
	_, errValidate := ValidateDevinModelsJSON(data)
	return errValidate
}
