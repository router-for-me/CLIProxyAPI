package config

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// renderConfigSavePatched saves persistCfg by comparing it, setting by setting,
// with the config the file describes and applying only the differences to the
// file's own node tree. Everything else is left exactly as it is. The result
// must load back as the config that was saved before it can reach disk. The
// returned config is the one loaded from the rendered bytes.
func renderConfigSavePatched(data []byte, persistCfg *Config) ([]byte, *Config, error) {
	if persistCfg == nil {
		return nil, nil, errors.New("no config to save")
	}
	current, err := validateStartupConfig(data, false)
	if err != nil {
		return nil, nil, fmt.Errorf("parse current config: %w", err)
	}
	before, err := encodeSettings(current.cfg)
	if err != nil {
		return nil, nil, err
	}
	after, err := encodeSettings(persistCfg.CloneForRuntime())
	if err != nil {
		return nil, nil, err
	}

	doc := current.docs[0]
	// Aliases and merge keys are expanded so a patch can never edit a shared anchor.
	root := expandConfigAliases(doc.Content[0])
	doc.Content[0] = root
	// With one spelling left per setting, an edit cannot miss or revive another one.
	removeConflictingConfigPaths(root)
	patcher := &configPatcher{root: root, v8: IsV8ConfigLayout(root)}
	for _, setting := range configSettings {
		previous, value := yamlPath(before, setting.path), yamlPath(after, setting.path)
		if setting.same(previous, value) {
			continue
		}
		if err = patcher.apply(setting, value, previous); err != nil {
			return nil, nil, fmt.Errorf("cannot save %s safely: %w", setting.path, err)
		}
	}
	// A setting written just now can override its deprecated inverse.
	removeConflictingConfigPaths(root)

	updated, err := renderConfigDocument(data, doc)
	if err != nil {
		return nil, nil, err
	}
	saved, err := verifySavedConfig(updated, len(current.docs), after)
	if err != nil {
		return nil, nil, err
	}
	return updated, saved, nil
}

// encodeSettings encodes cfg the way the loader would hold it: trimmed, deduplicated
// and with defaults filled in. It changes cfg.
func encodeSettings(cfg *Config) (*yaml.Node, error) {
	cfg.normalizeStartupConfig()
	if cfg.CredentialInFlight == (CredentialInFlightConfig{}) {
		cfg.CredentialInFlight = DefaultCredentialInFlightConfig() // a hand-built Config left it unset
	}
	cfg.sanitizeStartupConfig()
	var settings yaml.Node
	if err := settings.Encode((*legacyConfig)(cfg)); err != nil {
		return nil, err
	}
	return &settings, nil
}

// verifySavedConfig fails closed: the bytes about to be written must load as wanted.
func verifySavedConfig(updated []byte, documents int, wanted *yaml.Node) (*Config, error) {
	reloaded, err := validateStartupConfig(updated, false)
	if err != nil {
		return nil, fmt.Errorf("saved config does not load: %w", err)
	}
	if len(reloaded.docs) != documents {
		return nil, errors.New("save changed the number of config documents")
	}
	got, err := encodeSettings(reloaded.cfg)
	if err != nil {
		return nil, err
	}
	for _, setting := range configSettings {
		if !setting.same(yamlPath(got, setting.path), yamlPath(wanted, setting.path)) {
			return nil, fmt.Errorf("cannot save %s safely: the file would not load back as the value you saved", setting.path)
		}
	}
	return reloaded.cfg, nil
}

// directorySettings are held in memory with "~" and relative segments resolved, so
// they are compared resolved and the file keeps its own text.
var directorySettings = map[string]func(string) (string, error){
	"auth-dir":    ResolveAuthDir,
	"plugins.dir": ResolvePluginsDir,
}

// same reports whether two encoded values of the setting mean the same to the server.
func (s configSetting) same(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	if resolve := directorySettings[s.path]; resolve != nil {
		left, errLeft := resolve(a.Value)
		right, errRight := resolve(b.Value)
		if errLeft == nil && errRight == nil {
			return left == right
		}
	}
	return nodesEquivalent(a, b)
}

type configPatcher struct {
	root *yaml.Node
	v8   bool
}

// apply writes one changed setting. value is nil when the config omits it, and
// previous is what the file loaded as.
func (p *configPatcher) apply(setting configSetting, value, previous *yaml.Node) error {
	if family, ok := p.groupedFamily(setting); ok {
		return p.putCredentialFamily(family, setting, value, previous)
	}
	location, kind := setting.locate(p.root), setting.valueType.Kind()
	switch {
	case value == nil && kind == reflect.Bool:
		// Say false in place, so the line and its comment survive switching a setting off.
		value = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}
	case value == nil && kind == reflect.Map:
		// Clear it entry by entry, so entries the loader did not read stay.
		value = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	case value == nil:
		if location != "" {
			deleteYAMLPath(p.root, location)
		}
		return nil
	}
	if location == "" {
		location = setting.path
		if p.v8 {
			location = setting.spellings[0]
		}
		fresh := deepCopyNode(value)
		omitUnsetFields(fresh, setting.valueType)
		setYAMLPath(p.root, location, fresh)
		return nil
	}
	target := yamlPath(p.root, location)
	if err := patchNode(target, value, previous, setting.place()); err != nil {
		return err
	}
	// An emptied map goes away, except at the v8 spelling: {} there overrides a legacy map.
	if kind == reflect.Map && len(target.Content) == 0 && location == setting.path {
		deleteYAMLPath(p.root, location)
	}
	return nil
}

// groupedFamily reports a credential list that the file keeps, or should keep once
// it has one, as api-keys.<family> groups.
func (p *configPatcher) groupedFamily(setting configSetting) (string, bool) {
	for _, family := range v8KeyFamilies {
		if family.old != setting.path {
			continue
		}
		if yamlPath(p.root, "api-keys."+family.current) != nil {
			return family.current, true
		}
		// A legacy list of client keys can still occupy api-keys.
		return family.current, p.v8 && setting.locate(p.root) == "" && legacyPath(p.root, "api-keys") == nil
	}
	return "", false
}

// putCredentialFamily applies a changed credential list to a grouped v8 family.
// Groups and keys are edited in place and rearranged by moving their existing
// nodes, so unknown keys, comments and group names survive reordering, splitting
// a shared group and removals. A family that is not in the file yet is created.
func (p *configPatcher) putCredentialFamily(provider string, setting configSetting, value, previous *yaml.Node) error {
	if groups := yamlPath(p.root, "api-keys."+provider); groups != nil {
		return patchGroupedFamily(groups, provider, setting.place(), previous, value)
	}
	flat := deepCopyNode(value)
	omitUnsetFields(flat, setting.valueType)
	setYAMLPath(p.root, "api-keys."+provider, GroupLegacyKeys(flat, provider))
	return nil
}

// configPlace is a value's place in the schema: the Go type it loads into, and the
// loader itself. load runs a value through the loader and returns what it keeps, or nil.
type configPlace struct {
	valueType reflect.Type
	load      func(value *yaml.Node) *yaml.Node
}

// place returns the place of a setting. Its load decodes the value into the setting's
// field of an empty Config and encodes it with the loader's own normalization, so the
// saver repeats none of the loader's trim, fold or drop rules.
func (s configSetting) place() configPlace {
	return configPlace{valueType: s.valueType, load: func(value *yaml.Node) *yaml.Node {
		var cfg Config
		if value == nil || value.Decode(reflect.ValueOf(&cfg).Elem().FieldByIndex(s.index).Addr().Interface()) != nil {
			return nil
		}
		settings, err := encodeSettings(&cfg)
		if err != nil {
			return nil
		}
		return yamlPath(settings, s.path)
	}}
}

// child returns the place of the value under key. Loading goes through the parent with
// that key alone. A map element takes the single entry the parent keeps, because the
// loader may fold the key's case.
func (p configPlace) child(key string) (configPlace, bool) {
	child, isField := childType(p.valueType, key)
	return configPlace{valueType: child, load: func(value *yaml.Node) *yaml.Node {
		loaded := p.load(&yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value}})
		if p.valueType.Kind() == reflect.Map {
			if loaded == nil || len(loaded.Content) != 2 {
				return nil
			}
			return loaded.Content[1]
		}
		return mapValue(loaded, key)
	}}, isField
}

// item returns the place of one entry of a list. A struct entry loads laid over a copy of
// the whole wanted entry, since the loader drops an entry that lacks its identifying field.
func (p configPlace) item(entry *yaml.Node) configPlace {
	itemType := reflect.TypeFor[any]()
	if p.valueType.Kind() == reflect.Slice {
		itemType = p.valueType.Elem()
	}
	overlay := itemType.Kind() == reflect.Struct
	return configPlace{valueType: itemType, load: func(value *yaml.Node) *yaml.Node {
		item := value
		if overlay {
			item = deepCopyNode(entry)
			for k := 0; k+1 < len(value.Content); k += 2 {
				setYAMLPath(item, value.Content[k].Value, value.Content[k+1])
			}
		}
		loaded := p.load(&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{item}})
		if loaded == nil || len(loaded.Content) != 1 {
			return nil
		}
		return loaded.Content[0]
	}}
}

// loadedName returns the name the loader keeps for one map entry, given the file's own
// key node, and whether the loader keeps the entry at all.
func (p configPlace) loadedName(key, value *yaml.Node) (string, bool) {
	loaded := p.load(&yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{key, value}})
	if loaded == nil || len(loaded.Content) != 2 {
		return "", false
	}
	return loaded.Content[0].Value, true
}

// mapValue returns the value under key in a mapping, or nil when there is none.
func mapValue(mapping *yaml.Node, key string) *yaml.Node {
	if index := findMapKeyIndex(mapping, key); index >= 0 {
		return mapping.Content[index+1]
	}
	return nil
}

var errUnloadedEntries = errors.New("the file holds entries the server does not load, or lists them in another order; fix or remove them in the file first")

// groupedOwner remembers the group and key nodes behind one flat list item so
// edits can find them after earlier edits moved things around. key is nil for
// openai-compatibility, where a group is one entry.
type groupedOwner struct{ group, key *yaml.Node }

// groupNamer hands out group names that no existing group uses.
type groupNamer struct{ used map[string]bool }

func newGroupNamer(groups *yaml.Node) *groupNamer {
	namer := &groupNamer{used: map[string]bool{}}
	for _, group := range groups.Content {
		if name := yamlPath(group, "name"); name != nil {
			namer.used[name.Value] = true
		}
	}
	return namer
}

// split names the second and later parts of a group that had to be divided.
func (n *groupNamer) split(base string) string {
	for i := 2; ; i++ {
		if name := fmt.Sprintf("%s-%d", base, i); !n.used[name] {
			n.used[name] = true
			return name
		}
	}
}

// fresh names a group created for a new entry, numbering after the existing groups.
func (n *groupNamer) fresh(provider string, existing int) string {
	for i := existing + 1; ; i++ {
		if name := fmt.Sprintf("%s-%d", provider, i); !n.used[name] {
			n.used[name] = true
			return name
		}
	}
}

// patchGroupedFamily edits groups so that expanding them yields after. before is
// the effective flat list the file produced. It refuses when the file holds
// credentials the loader dropped, because then the flat entries cannot be matched
// to file nodes.
func patchGroupedFamily(groups *yaml.Node, provider string, place configPlace, before, after *yaml.Node) error {
	openAI := provider == "openai-compatibility"
	var owners []groupedOwner
	for _, group := range groups.Content {
		if openAI {
			owners = append(owners, groupedOwner{group: group})
			continue
		}
		for _, key := range yamlPath(group, "keys").Content {
			owners = append(owners, groupedOwner{group: group, key: key})
		}
	}
	if len(owners) != len(before.Content) {
		return errUnloadedEntries
	}
	namer := newGroupNamer(groups)
	existingGroups := len(groups.Content)

	pair, used := pairEntries(before.Content, after.Content)
	if !openAI {
		var err error
		if before, err = adoptSharedBaseURLs(owners, pair, before, after, place); err != nil {
			return err
		}
	}
	for i, j := range pair {
		if j < 0 || nodesEquivalent(before.Content[j], after.Content[i]) {
			continue
		}
		if err := patchGroupedEntry(owners, used, j, provider, place.item(after.Content[i]), before.Content[j], after.Content[i], namer); err != nil {
			return err
		}
	}
	rebuilt := rebuildGroupedFamily(owners, pair, after, provider, place, namer, existingGroups)
	if !openAI {
		rebuilt = keepEmptyGroups(groups.Content, rebuilt)
	}
	groups.Content = rebuilt
	return nil
}

// keepEmptyGroups returns rebuilt with the groups that have no keys put back where
// original had them: after the nearest earlier group that survives, or at the front.
func keepEmptyGroups(original, rebuilt []*yaml.Node) []*yaml.Node {
	survived := make(map[*yaml.Node]bool, len(rebuilt))
	for _, group := range rebuilt {
		survived[group] = true
	}
	var front []*yaml.Node
	afterSurvivor := make(map[*yaml.Node][]*yaml.Node)
	var nearest *yaml.Node
	for _, group := range original {
		if survived[group] {
			nearest = group
			continue
		}
		if len(yamlPath(group, "keys").Content) != 0 {
			continue
		}
		if nearest == nil {
			front = append(front, group)
		} else {
			afterSurvivor[nearest] = append(afterSurvivor[nearest], group)
		}
	}
	out := append([]*yaml.Node(nil), front...)
	for _, group := range rebuilt {
		out = append(out, group)
		out = append(out, afterSurvivor[group]...)
	}
	return out
}

// adoptSharedBaseURLs edits a group's own base-url when every surviving key of
// that group moves to the same new one, instead of splitting each key off. It
// returns before with those keys' base-url brought in line, so they read as unchanged.
func adoptSharedBaseURLs(owners []groupedOwner, pair []int, before, after *yaml.Node, place configPlace) (*yaml.Node, error) {
	type member struct{ wanted, previous int }
	members := map[*yaml.Node][]member{}
	var order []*yaml.Node
	for i, j := range pair {
		if j < 0 {
			continue
		}
		group := owners[j].group
		if _, seen := members[group]; !seen {
			order = append(order, group)
		}
		members[group] = append(members[group], member{i, j})
	}
	baseURL := func(entry *yaml.Node) *yaml.Node { return yamlPath(entry, "base-url") }
	adopted := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: append([]*yaml.Node(nil), before.Content...)}
	for _, group := range order {
		list := members[group]
		if len(list) < 2 {
			continue
		}
		wantedEntry := place.item(after.Content[list[0].wanted])
		wanted, previous := baseURL(after.Content[list[0].wanted]), baseURL(before.Content[list[0].previous])
		if wanted == nil || previous == nil || nodesEquivalent(wanted, previous) || vanishesWhenAdded(wanted, wantedEntry, "base-url") {
			continue
		}
		uniform := true
		for _, m := range list {
			override := findMapKeyIndex(owners[m.previous].key, "base-url") >= 0
			other := baseURL(after.Content[m.wanted])
			if override || other == nil || !nodesEquivalent(other, wanted) {
				uniform = false
				break
			}
		}
		if !uniform {
			continue
		}
		onlyBaseURL := func(value *yaml.Node) *yaml.Node {
			return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!str", Value: "base-url"}, value}}
		}
		if err := applyWantedFields(group, onlyBaseURL(wanted), onlyBaseURL(previous), wantedEntry); err != nil {
			return nil, err
		}
		for _, m := range list {
			entry := deepCopyNode(before.Content[m.previous])
			setYAMLPath(entry, "base-url", wanted)
			adopted.Content[m.previous] = entry
		}
	}
	return adopted, nil
}

// pairEntries pairs each wanted entry with a previous one: equal entries first, then
// entries with the same identity, then edited entries between two matched neighbours,
// and last a unique counterpart sharing the primary field. Among identical candidates
// the one in list order wins; among candidates with the same identity, the one sharing
// the most equal values.
func pairEntries(before, after []*yaml.Node) ([]int, []bool) {
	used := make([]bool, len(before))
	pair := make([]int, len(after))
	for i := range pair {
		pair[i] = -1
	}
	for i, wanted := range after {
		if pair[i] >= 0 {
			continue
		}
		if j := pickInOrder(len(before), used, precedingPair(pair, i), func(j int) bool { return nodesEquivalent(before[j], wanted) }); j >= 0 {
			pair[i], used[j] = j, true
		}
	}
	for i, wanted := range after {
		id := explicitElementIdentity(wanted)
		if pair[i] >= 0 || id == "" {
			continue
		}
		if j := bestSharedCandidate(before, used, wanted, func(old *yaml.Node) bool { return explicitElementIdentity(old) == id }); j >= 0 {
			pair[i], used[j] = j, true
		}
	}
	zipUnmatchedGaps(pair, used, len(before))
	pairByPrimaryField(pair, used, before, after)
	return pair, used
}

// pairByPrimaryField pairs an unmatched entry with the one unmatched counterpart that
// shares its primary field, when that is unambiguous on both sides.
func pairByPrimaryField(pair []int, used []bool, before, after []*yaml.Node) {
	for i, wanted := range after {
		primary := primaryElementIdentity(wanted)
		if pair[i] >= 0 || primary == "" {
			continue
		}
		candidate, candidates, competitors := -1, 0, 0
		for j, old := range before {
			if !used[j] && primaryElementIdentity(old) == primary {
				candidate = j
				candidates++
			}
		}
		for k, other := range after {
			if pair[k] < 0 && primaryElementIdentity(other) == primary {
				competitors++
			}
		}
		if candidates == 1 && competitors == 1 {
			pair[i], used[candidate] = candidate, true
		}
	}
}

// bestSharedCandidate returns the unused candidate matching wanted that shares the most
// equal values with it; a tie goes to list order.
func bestSharedCandidate(before []*yaml.Node, used []bool, wanted *yaml.Node, matches func(*yaml.Node) bool) int {
	best, bestShared := -1, -1
	for j, old := range before {
		if used[j] || !matches(old) {
			continue
		}
		if shared := sharedValues(old, wanted); shared > bestShared {
			best, bestShared = j, shared
		}
	}
	return best
}

// sharedValues counts the keys of old whose values equal the same key's value in wanted.
func sharedValues(old, wanted *yaml.Node) int {
	shared := 0
	for i := 0; i+1 < len(old.Content); i += 2 {
		for k := 0; k+1 < len(wanted.Content); k += 2 {
			if old.Content[i].Value == wanted.Content[k].Value && nodesEquivalent(old.Content[i+1], wanted.Content[k+1]) {
				shared++
				break
			}
		}
	}
	return shared
}

// precedingPair is the previous index paired with the closest earlier wanted entry.
func precedingPair(pair []int, i int) int {
	for k := i - 1; k >= 0; k-- {
		if pair[k] >= 0 {
			return pair[k]
		}
	}
	return -1
}

// pickInOrder picks the first unused match after last, or else the first unused
// match, so identical entries keep their relative order.
func pickInOrder(n int, used []bool, last int, matches func(int) bool) int {
	first := -1
	for j := 0; j < n; j++ {
		if used[j] || !matches(j) {
			continue
		}
		if j > last {
			return j
		}
		if first < 0 {
			first = j
		}
	}
	return first
}

// hasKeyOverride reports a key that sets field itself; a null value inherits the group's.
func hasKeyOverride(keyNode *yaml.Node, field string) bool {
	value := yamlPath(keyNode, field)
	return value != nil && value.Tag != "!!null"
}

// clearsWithEmptyString lists the fields whose empty string loads as cleared.
func clearsWithEmptyString(field string) bool { return field == "prefix" || field == "proxy-url" }

func isGroupLevelField(provider, field string) bool {
	return field == "base-url" || IsAllowedV8GroupField(provider, field)
}

// needsOwnGroup reports whether editing one key of a shared group can only be
// expressed by moving that key into a group of its own.
func needsOwnGroup(provider string, entry configPlace, group, keyNode, before, after *yaml.Node) bool {
	hasOverride := func(field string) bool { return hasKeyOverride(keyNode, field) }
	for i := 0; i+1 < len(after.Content); i += 2 {
		field := after.Content[i].Value
		if !isGroupLevelField(provider, field) {
			continue
		}
		if index := findMapKeyIndex(before, field); index >= 0 && nodesEquivalent(before.Content[index+1], after.Content[i+1]) {
			continue
		}
		if field == "connection-pool" && hasOverride(field) || field == "base-url" && !hasOverride(field) {
			return true
		}
		if hasOverride(field) {
			continue
		}
		// Without an override of its own the change would be written to the key, where a
		// default or empty value is dropped and a pool block only merges onto the group's.
		if field == "connection-pool" && yamlPath(group, "connection-pool") != nil || vanishesWhenAdded(after.Content[i+1], entry, field) {
			return true
		}
	}
	for i := 0; i+1 < len(before.Content); i += 2 {
		field := before.Content[i].Value
		if !isGroupLevelField(provider, field) || findMapKeyIndex(after, field) >= 0 {
			continue
		}
		overrideOnly := findMapKeyIndex(group, field) < 0 && hasOverride(field)
		clearsOverride := hasOverride(field) && clearsWithEmptyString(field) && before.Content[i+1].Kind == yaml.ScalarNode && before.Content[i+1].Tag == "!!str"
		if !overrideOnly && !clearsOverride {
			return true
		}
	}
	return false
}

// vanishesWhenAdded reports a value that is not written as a new field.
func vanishesWhenAdded(value *yaml.Node, entry configPlace, field string) bool {
	fieldPlace, _ := entry.child(field)
	fresh := deepCopyNode(value)
	omitUnsetFields(fresh, fieldPlace.valueType)
	return isUnsetField(fresh, fieldPlace.valueType)
}

// patchGroupedEntry applies the change of one flat entry (owners[j]) to its group
// and key nodes. A key that shares its group with surviving siblings and needs a
// group-level change is first moved into a copy of its group.
func patchGroupedEntry(owners []groupedOwner, alive []bool, j int, provider string, entry configPlace, before, after *yaml.Node, namer *groupNamer) error {
	owner := &owners[j]
	if owner.key == nil {
		// A group is one entry that spells its api-key-entries "keys".
		name := owner.group.Content[findMapKeyIndex(owner.group, "keys")]
		name.Value = "api-key-entries"
		if err := patchMapping(owner.group, after, before, entry); err != nil {
			return err
		}
		name.Value = "keys"
		if findMapKeyIndex(owner.group, "keys") < 0 {
			// A provider without keys is still a provider: the loader requires the list.
			setYAMLPath(owner.group, "keys", &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"})
		}
		return nil
	}
	siblings := 0
	for k := range owners {
		if alive[k] && owners[k].group == owner.group {
			siblings++
		}
	}
	single := siblings <= 1
	if !single && needsOwnGroup(provider, entry, owner.group, owner.key, before, after) {
		owner.group = cloneGroupShell(owner.group, namer)
		single = true
	}
	group, keyNode := owner.group, owner.key
	wanted := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	known := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	hasOverride := func(field string) bool { return hasKeyOverride(keyNode, field) }
	for i := 0; i+1 < len(after.Content); i += 2 {
		field := after.Content[i].Value
		if !isGroupLevelField(provider, field) {
			wanted.Content = append(wanted.Content, after.Content[i], after.Content[i+1])
			continue
		}
		previousValue := yamlPath(before, field)
		if previousValue != nil && nodesEquivalent(previousValue, after.Content[i+1]) {
			continue
		}
		if field == "connection-pool" && hasOverride(field) {
			if err := patchOverriddenConnectionPool(group, keyNode, previousValue, after.Content[i+1], entry); err != nil {
				return err
			}
			continue
		}
		pair := func(value *yaml.Node) *yaml.Node {
			return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{after.Content[i], value}}
		}
		target := keyNode
		if single && !hasOverride(field) {
			target = group
		}
		var knownPair *yaml.Node
		if previousValue != nil {
			knownPair = pair(previousValue)
		}
		if err := applyWantedFields(target, pair(after.Content[i+1]), knownPair, entry); err != nil {
			return err
		}
	}
	for i := 0; i+1 < len(before.Content); i += 2 {
		field := before.Content[i].Value
		if !isGroupLevelField(provider, field) {
			known.Content = append(known.Content, before.Content[i], before.Content[i+1])
			continue
		}
		if findMapKeyIndex(after, field) >= 0 {
			continue
		}
		switch {
		case single:
			deleteYAMLPath(group, field)
			deleteYAMLPath(keyNode, field)
		case findMapKeyIndex(group, field) < 0 && hasOverride(field):
			deleteYAMLPath(keyNode, field)
		default:
			// Clearing a key override of an inherited scalar: an explicit empty value wins over the group's.
			setYAMLPath(keyNode, field, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""})
		}
	}
	return patchMapping(keyNode, wanted, known, entry)
}

// patchOverriddenConnectionPool makes group block merged with the key's override
// equal wanted. The group belongs to this key alone, so a sub-field the loader knew
// that wanted no longer has is deleted from both blocks and a changed one is written
// to the override. Keys the schema does not know stay in both blocks.
func patchOverriddenConnectionPool(group, keyNode, previous, wanted *yaml.Node, entry configPlace) error {
	override := yamlPath(keyNode, "connection-pool")
	if override == nil || override.Kind != yaml.MappingNode || wanted.Kind != yaml.MappingNode {
		return fmt.Errorf("cannot edit connection-pool safely: unexpected layout")
	}
	for _, block := range []*yaml.Node{yamlPath(group, "connection-pool"), override} {
		if block != nil && block.Kind == yaml.MappingNode {
			removeVanishedKnownKeys(block, wanted, previous)
		}
	}
	pool, _ := entry.child("connection-pool")
	return applyWantedFields(override, wanted, previous, pool)
}

// cloneGroupShell copies a group's own fields (not its keys) so some of its keys
// can move into a group of their own with the same inherited settings.
func cloneGroupShell(group *yaml.Node, namer *groupNamer) *yaml.Node {
	shell := deepCopyNode(group)
	stripNodeComments(shell)
	ClearConfigNodePositions(shell)
	if index := findMapKeyIndex(shell, "keys"); index >= 0 {
		shell.Content[index+1] = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	}
	if name := yamlPath(group, "name"); name != nil {
		setYAMLPath(shell, "name", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: namer.split(name.Value)})
	}
	return shell
}

func stripNodeComments(node *yaml.Node) {
	node.HeadComment, node.LineComment, node.FootComment = "", "", ""
	for _, child := range node.Content {
		stripNodeComments(child)
	}
}

type groupSegment struct {
	group *yaml.Node
	keys  []*yaml.Node
	fresh bool
}

// rebuildGroupedFamily lays the groups out again in the order of after. Matched
// entries keep their key nodes, consecutive keys of one group stay together, a
// group that has to appear twice is split with cloneGroupShell, and new entries
// join a neighbouring group with the same shared fields or get a group of their own.
func rebuildGroupedFamily(owners []groupedOwner, pair []int, after *yaml.Node, provider string, place configPlace, namer *groupNamer, existingGroups int) []*yaml.Node {
	openAI := provider == "openai-compatibility"
	var segments []groupSegment
	for i, item := range after.Content {
		if j := pair[i]; j >= 0 {
			owner := owners[j]
			if openAI {
				segments = append(segments, groupSegment{group: owner.group})
				continue
			}
			if n := len(segments); n > 0 && segments[n-1].group == owner.group {
				segments[n-1].keys = append(segments[n-1].keys, owner.key)
				continue
			}
			segment := groupSegment{group: owner.group, keys: []*yaml.Node{owner.key}}
			if len(segments) == 1 && segments[0].fresh && sameGroupFields(owner.group, segments[0].group) {
				segment.keys = append(segments[0].keys, owner.key)
				segments = segments[:0]
			}
			segments = append(segments, segment)
			continue
		}
		flat := deepCopyNode(item)
		omitUnsetFields(flat, place.item(item).valueType)
		fresh := GroupLegacyKeys(&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{flat}}, provider).Content[0]
		if openAI {
			segments = append(segments, groupSegment{group: fresh})
			continue
		}
		key := yamlPath(fresh, "keys").Content[0]
		if n := len(segments); n > 0 && sameGroupFields(segments[n-1].group, fresh) {
			segments[n-1].keys = append(segments[n-1].keys, key)
			continue
		}
		segments = append(segments, groupSegment{group: fresh, keys: []*yaml.Node{key}, fresh: true})
	}
	seen := map[*yaml.Node]bool{}
	out := make([]*yaml.Node, 0, len(segments))
	for _, segment := range segments {
		group := segment.group
		switch {
		case openAI:
		case segment.fresh:
			setYAMLPath(group, "name", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: namer.fresh(provider, existingGroups)})
		case seen[group]:
			group = cloneGroupShell(group, namer)
		}
		seen[segment.group] = true
		if !openAI {
			yamlPath(group, "keys").Content = segment.keys
		}
		out = append(out, group)
	}
	return out
}

func sameGroupFields(a, b *yaml.Node) bool {
	fields := func(group *yaml.Node) *yaml.Node {
		out := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for i := 0; i+1 < len(group.Content); i += 2 {
			if name := group.Content[i].Value; name != "name" && name != "keys" {
				out.Content = append(out.Content, group.Content[i], group.Content[i+1])
			}
		}
		return out
	}
	return nodesEquivalent(fields(a), fields(b))
}

// patchNode changes an existing value into wanted. known is what the file's value
// loaded as, and place says what the loader does there. Comments, unknown keys and
// quotes survive.
func patchNode(node, wanted, known *yaml.Node, place configPlace) error {
	if known == nil || known.Kind != wanted.Kind {
		// The loader produced nothing from the file's value, so none of it is known.
		known = &yaml.Node{Kind: wanted.Kind}
	}
	switch {
	case node.Kind == yaml.MappingNode && wanted.Kind == yaml.MappingNode:
		return patchMapping(node, wanted, known, place)
	case node.Kind == yaml.SequenceNode && wanted.Kind == yaml.SequenceNode:
		if handled, err := patchMappingSequence(node, wanted, known, place); err != nil || handled {
			return err
		}
		patchScalarList(node, wanted, known)
		return nil
	}
	head, line, foot, style := node.HeadComment, node.LineComment, node.FootComment, node.Style
	*node = *deepCopyNode(wanted)
	omitUnsetFields(node, place.valueType)
	node.HeadComment, node.LineComment, node.FootComment = head, line, foot
	if node.Tag == "!!str" && style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		node.Style = style
	}
	return nil
}

// patchScalarList keeps the file's own node, and so its comment, for every value that stays.
func patchScalarList(node, wanted, known *yaml.Node) {
	original, loaded := node.Content, node.Content
	if len(known.Content) == len(original) {
		loaded = known.Content // the loader may trim or lowercase what the file says
	}
	used, last := make([]bool, len(original)), -1
	node.Content = make([]*yaml.Node, len(wanted.Content))
	for i, value := range wanted.Content {
		if j := pickInOrder(len(original), used, last, func(j int) bool { return nodesEquivalent(loaded[j], value) }); j >= 0 {
			node.Content[i], used[j], last = original[j], true, j
			continue
		}
		node.Content[i] = deepCopyNode(value)
	}
}

// omitUnsetFields drops the struct fields of a new value that are still at Go's zero
// value, which is what the loader gives an absent key. A pointer field is unset only
// while nil, and the content of maps and free-form values is data.
func omitUnsetFields(node *yaml.Node, valueType reflect.Type) {
	for valueType.Kind() == reflect.Pointer {
		valueType = valueType.Elem()
	}
	switch valueType.Kind() {
	case reflect.Slice:
		for _, child := range node.Content {
			omitUnsetFields(child, valueType.Elem())
		}
	case reflect.Map:
		for i := 1; i < len(node.Content); i += 2 {
			omitUnsetFields(node.Content[i], valueType.Elem())
		}
	case reflect.Struct:
		var kept []*yaml.Node
		for i := 0; i+1 < len(node.Content); i += 2 {
			if fieldType, isField := childType(valueType, node.Content[i].Value); isField {
				omitUnsetFields(node.Content[i+1], fieldType)
				if isUnsetField(node.Content[i+1], fieldType) {
					continue
				}
			}
			kept = append(kept, node.Content[i], node.Content[i+1])
		}
		node.Content = kept
	}
}

func isUnsetField(node *yaml.Node, fieldType reflect.Type) bool {
	if fieldType.Kind() == reflect.Pointer {
		return node.Tag == "!!null"
	}
	if node.Kind != yaml.ScalarNode {
		return len(node.Content) == 0
	}
	var zero yaml.Node
	return zero.Encode(reflect.Zero(fieldType).Interface()) == nil && node.Tag == zero.Tag && node.Value == zero.Value
}

// childType returns the type of the value under key: a struct field, a map element, or
// free-form data (any) for everything the schema does not describe.
func childType(parent reflect.Type, key string) (child reflect.Type, isField bool) {
	for parent.Kind() == reflect.Pointer {
		parent = parent.Elem()
	}
	switch {
	case parent.Kind() == reflect.Map:
		return parent.Elem(), false
	case parent.Kind() == reflect.Struct && parent != reflect.TypeFor[PluginInstanceConfig]():
		if field, ok := yamlFieldType(parent, key); ok {
			return field, true
		}
	}
	return reflect.TypeFor[any](), false
}

// patchMapping merges wanted into node. A key missing from wanted is removed only
// when known had it, so keys the schema does not know survive.
func patchMapping(node, wanted, known *yaml.Node, place configPlace) error {
	if place.valueType.Kind() == reflect.Map {
		wanted, known = deepCopyNode(wanted), deepCopyNode(known)
		if err := adoptKeySpelling(node, wanted, known, place); err != nil {
			return err
		}
	}
	if err := applyWantedFields(node, wanted, known, place); err != nil {
		return err
	}
	removeVanishedKnownKeys(node, wanted, known)
	return nil
}

// adoptKeySpelling respells the keys of wanted and known the way the file writes them.
// The loader decides which spelling of a name it keeps, so the file's entries are sorted
// by the name each one loads as. A name the file keeps under several spellings cannot be
// changed, but deleting it removes every spelling. A name it keeps under none takes the
// spelling of a dropped entry that loads as the wanted value, so that entry is reused
// rather than duplicated.
func adoptKeySpelling(file, wanted, known *yaml.Node, place configPlace) error {
	kept := make(map[string][]string)
	var dropped []*yaml.Node
	for i := 0; i+1 < len(file.Content); i += 2 {
		name, ok := place.loadedName(file.Content[i], file.Content[i+1])
		if !ok {
			dropped = append(dropped, file.Content[i])
			continue
		}
		kept[name] = append(kept[name], file.Content[i].Value)
	}
	for _, name := range mappingNames(wanted, known) {
		want, had := findMapKeyIndex(wanted, name), findMapKeyIndex(known, name)
		if want >= 0 && had >= 0 && nodesEquivalent(wanted.Content[want+1], known.Content[had+1]) {
			continue
		}
		spellings := kept[name]
		switch {
		case len(spellings) > 1 && want < 0:
			// Renaming known to the first spelling and adding the rest makes removeVanishedKnownKeys
			// drop exactly the kept spellings; a dropped entry under the loader's name stays.
			respellKey(known, name, spellings[0])
			for _, spelling := range spellings[1:] {
				known.Content = append(known.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: spelling}, known.Content[had+1])
			}
		case len(spellings) > 1:
			return fmt.Errorf("the file holds %q in several spellings that differ by letter case or surrounding spaces, which the server merges; keep one spelling before editing it", name)
		case len(spellings) == 1:
			respellKey(wanted, name, spellings[0])
			respellKey(known, name, spellings[0])
		case want >= 0:
			if spelling, ok := droppedSpelling(dropped, place, name, wanted.Content[want+1]); ok {
				respellKey(wanted, name, spelling)
			}
		}
	}
	return nil
}

// droppedSpelling returns the spelling of a dropped entry that loads as name with value,
// preferring the exact name.
func droppedSpelling(dropped []*yaml.Node, place configPlace, name string, value *yaml.Node) (string, bool) {
	spelling, found := "", false
	for _, key := range dropped {
		if loaded, ok := place.loadedName(key, value); !ok || loaded != name {
			continue
		}
		if key.Value == name {
			return name, true
		}
		if !found {
			spelling, found = key.Value, true
		}
	}
	return spelling, found
}

// respellKey gives the key of name in mapping the spelling the file uses.
func respellKey(mapping *yaml.Node, name, spelling string) {
	if index := findMapKeyIndex(mapping, name); index >= 0 {
		mapping.Content[index].Value = spelling
	}
}

// mappingNames lists the keys of the mappings in order, each once.
func mappingNames(mappings ...*yaml.Node) []string {
	var names []string
	for _, mapping := range mappings {
		for k := 0; k+1 < len(mapping.Content); k += 2 {
			if name := mapping.Content[k].Value; !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return names
}

// explicitElementIdentity is the value of the first well-known identifying field
// (id, name, api-key, ...). Unlike sequenceElementIdentity it never falls back to
// "the first scalar", which depends on field order and cannot identify an entry.
func explicitElementIdentity(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	// An alias entry is identified by the pair: one model name may carry several aliases.
	if name, alias := mappingScalarValue(node, "name"), mappingScalarValue(node, "alias"); name != "" && alias != "" {
		return "name=" + name + "|alias=" + alias
	}
	return primaryElementIdentity(node)
}

// primaryElementIdentity is the value of the first well-known identifying field alone.
func primaryElementIdentity(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	for _, key := range []string{"id", "name", "alias", "api-key", "api_key", "apikey", "key", "provider", "model"} {
		if value := mappingScalarValue(node, key); value != "" {
			return key + "=" + value
		}
	}
	return ""
}

// patchMappingSequence updates a list of mappings entry by entry. Wanted entries
// are paired with the entries the file produced before the change (both are
// effective values, so equality and identity are meaningful), and those are mapped
// one to one onto the entries in the file. Matched entries are patched in place,
// removed ones leave the list, and new ones are inserted at their position.
//
// It reports handled=false without an error when the list does not consist of
// mappings. When the file holds entries the loader did not produce (dropped,
// merged or normalized away) the entries cannot be told apart safely, so the edit
// is refused with an error rather than risking another entry's data or a key the
// user wrote.
func patchMappingSequence(dst, src, previous *yaml.Node, place configPlace) (bool, error) {
	mappings := 0
	for _, list := range []*yaml.Node{src, dst, previous} {
		for _, node := range list.Content {
			if node.Kind != yaml.MappingNode {
				return false, nil
			}
			mappings++
		}
	}
	if mappings == 0 {
		return false, nil
	}
	fileFor := alignFileEntries(dst.Content, previous.Content)
	if fileFor == nil {
		return false, errUnloadedEntries
	}
	pair, _ := pairEntries(previous.Content, src.Content)
	for i, j := range pair {
		if j >= 0 && !nodesEquivalent(previous.Content[j], src.Content[i]) {
			if err := patchMapping(fileFor[j], src.Content[i], previous.Content[j], place.item(src.Content[i])); err != nil {
				return false, err
			}
		}
	}
	// Entries the loader did not produce stay exactly as written, in front of the rest.
	mapped := make(map[*yaml.Node]bool, len(fileFor))
	for _, entry := range fileFor {
		mapped[entry] = true
	}
	rebuilt := make([]*yaml.Node, 0, len(src.Content))
	for _, entry := range dst.Content {
		if !mapped[entry] {
			rebuilt = append(rebuilt, entry)
		}
	}
	for i, wanted := range src.Content {
		if pair[i] >= 0 {
			rebuilt = append(rebuilt, fileFor[pair[i]])
			continue
		}
		fresh := deepCopyNode(wanted)
		omitUnsetFields(fresh, place.item(wanted).valueType)
		rebuilt = append(rebuilt, fresh)
	}
	dst.Content = rebuilt
	return true, nil
}

// zipUnmatchedGaps pairs, within each stretch between two matched neighbours, the
// unmatched wanted entries with the unused previous entries when both counts are
// equal. A reordered list (matches out of order) is left alone.
func zipUnmatchedGaps(pair []int, used []bool, previousLen int) {
	previousAnchor, wantedStart := -1, 0
	zip := func(wantedEnd, previousEnd int) {
		var wanted, previous []int
		for i := wantedStart; i < wantedEnd; i++ {
			if pair[i] < 0 {
				wanted = append(wanted, i)
			}
		}
		for j := previousAnchor + 1; j < previousEnd; j++ {
			if !used[j] {
				previous = append(previous, j)
			}
		}
		if len(wanted) != len(previous) {
			return
		}
		for k := range wanted {
			pair[wanted[k]], used[previous[k]] = previous[k], true
		}
	}
	for i := range pair {
		j := pair[i]
		if j < 0 {
			continue
		}
		if j <= previousAnchor {
			return
		}
		zip(i, j)
		previousAnchor, wantedStart = j, i+1
	}
	zip(len(pair), previousLen)
}

// alignFileEntries maps every effective entry to the file entry that produced
// it. That is only certain when both lists have the same length and the entries
// that carry an identifying field agree on it; otherwise it returns nil.
func alignFileEntries(file, effective []*yaml.Node) []*yaml.Node {
	if len(effective) == 0 {
		// Nothing was loaded, so every file entry is one the loader dropped.
		return []*yaml.Node{}
	}
	if len(file) != len(effective) {
		return nil
	}
	for i := range file {
		fileID, effectiveID := explicitElementIdentity(file[i]), explicitElementIdentity(effective[i])
		if fileID != "" && effectiveID != "" && strings.TrimSpace(fileID) != strings.TrimSpace(effectiveID) {
			return nil
		}
	}
	return append([]*yaml.Node(nil), file...)
}

func nodesEquivalent(a, b *yaml.Node) bool {
	var left, right any
	if a.Decode(&left) != nil || b.Decode(&right) != nil {
		return false
	}
	return reflect.DeepEqual(comparableValue(left), comparableValue(right))
}

// nanMarker stands in for a NaN, which reflect.DeepEqual never finds equal to itself.
type nanMarker struct{}

// comparableValue replaces each NaN in a decoded YAML value with nanMarker, so two
// files holding .nan compare as equal.
func comparableValue(value any) any {
	switch typed := value.(type) {
	case float64:
		if math.IsNaN(typed) {
			return nanMarker{}
		}
	case map[string]any:
		for key, child := range typed {
			typed[key] = comparableValue(child)
		}
	case map[any]any:
		for key, child := range typed {
			typed[key] = comparableValue(child)
		}
	case []any:
		for i, child := range typed {
			typed[i] = comparableValue(child)
		}
	}
	return value
}

// applyWantedFields writes every changed field of wanted into node without removing anything.
func applyWantedFields(node, wanted, known *yaml.Node, place configPlace) error {
	for k := 0; k+1 < len(wanted.Content); k += 2 {
		key, value := wanted.Content[k], wanted.Content[k+1]
		previous := mapValue(known, key.Value)
		// An unchanged value keeps the file's own text, even when the loader normalizes it
		// and even when it is a default the loader filled in.
		if previous != nil && nodesEquivalent(previous, value) {
			continue
		}
		fieldPlace, isField := place.child(key.Value)
		if current := mapValue(node, key.Value); current != nil {
			if err := patchNode(current, value, previous, fieldPlace); err != nil {
				return err
			}
			continue
		}
		fresh := deepCopyNode(value)
		omitUnsetFields(fresh, fieldPlace.valueType)
		if !isField || !isUnsetField(fresh, fieldPlace.valueType) {
			node.Content = append(node.Content, deepCopyNode(key), fresh)
		}
	}
	return nil
}

// removeVanishedKnownKeys drops the keys of element that the loader knew (they are in
// known) but wanted no longer has; keys unknown to the schema stay.
func removeVanishedKnownKeys(element, wanted, known *yaml.Node) {
	if known == nil || known.Kind != yaml.MappingNode {
		return
	}
	for k := 0; k+1 < len(element.Content); {
		key := element.Content[k].Value
		if findMapKeyIndex(wanted, key) < 0 && findMapKeyIndex(known, key) >= 0 {
			element.Content = append(element.Content[:k], element.Content[k+2:]...)
			continue
		}
		k += 2
	}
}
