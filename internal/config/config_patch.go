package config

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// renderConfigSavePatched saves persistCfg by diffing it against the config the
// file currently describes and applying only the differences to the file's own
// node tree. Keys the caller did not change, unknown keys, defaults that were
// never written and the file's layout (legacy or v8) are left exactly as they
// are. The result is verified by re-parsing before it can reach disk.
func renderConfigSavePatched(data []byte, persistCfg *Config) ([]byte, error) {
	docs, err := decodeConfigStream(data)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 || docs[0].Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected root mapping node")
	}
	if err = validateConfigYAMLShape(docs[0].Content[0]); err != nil {
		return nil, err
	}
	original := docs[0]
	// Aliases and merge keys are expanded so a patch can never edit a shared anchor.
	original.Content[0] = expandConfigAliases(original.Content[0])

	beforeCfg, err := ParseConfigBytes(data)
	if err != nil {
		return nil, fmt.Errorf("parse current config: %w", err)
	}
	var before, after yaml.Node
	if err = before.Encode((*legacyConfig)(beforeCfg)); err != nil {
		return nil, err
	}
	if err = after.Encode((*legacyConfig)(persistCfg)); err != nil {
		return nil, err
	}

	// Credential lists are saved as the loader reads them back (trimmed, deduplicated,
	// without entries it drops), so a list a caller built by hand cannot leave entries
	// in the file that make every later edit of that family refuse.
	expected := persistCfg.CloneForRuntime()
	expected.sanitizeCredentialLists()
	var expectedNode yaml.Node
	if err = expectedNode.Encode((*legacyConfig)(expected)); err != nil {
		return nil, err
	}
	for _, family := range v8KeyFamilies {
		adoptMapEntry(&after, &expectedNode, family.old)
	}

	patcher := &configPatcher{root: original.Content[0], v8: IsV8ConfigLayout(original.Content[0]), after: &after}
	if err = patcher.diff(&before, &after, nil); err != nil {
		return nil, err
	}
	if patcher.err != nil {
		return nil, patcher.err
	}

	updated, err := renderConfigDocument(data, original)
	if err != nil {
		return nil, err
	}
	reloaded, err := verifyPatchedConfig(updated, len(docs))
	if err != nil {
		return nil, err
	}
	if err = verifyEditedCredentialFamilies(reloaded, &before, &after, &expectedNode); err != nil {
		return nil, err
	}
	return updated, nil
}

// adoptMapEntry makes dst's key hold src's value (or lack it, as src does).
func adoptMapEntry(dst, src *yaml.Node, key string) {
	from, to := findMapKeyIndex(src, key), findMapKeyIndex(dst, key)
	switch {
	case from >= 0 && to >= 0:
		dst.Content[to+1] = src.Content[from+1]
	case from >= 0:
		dst.Content = append(dst.Content, src.Content[from], src.Content[from+1])
	case to >= 0:
		dst.Content = append(dst.Content[:to], dst.Content[to+2:]...)
	}
}

func (cfg *Config) sanitizeCredentialLists() {
	cfg.SanitizeGeminiKeys()
	cfg.SanitizeInteractionsKeys()
	cfg.SanitizeVertexCompatKeys()
	cfg.SanitizeCodexKeys()
	cfg.SanitizeXAIKeys()
	cfg.SanitizeMetaKeys()
	cfg.SanitizeClaudeKeys()
	cfg.SanitizeOpenAICompatibility()
}

// verifyEditedCredentialFamilies refuses a save whose credential lists, once the
// file is loaded again, differ from what the caller asked for. Those lists are
// rearranged node by node, and a layout that parses can still change a setting.
func verifyEditedCredentialFamilies(reloaded *Config, before, after, expected *yaml.Node) error {
	var reloadedNode yaml.Node
	for _, family := range v8KeyFamilies {
		if sameCredentialList(before, after, family.old) {
			continue
		}
		if reloadedNode.Kind == 0 {
			if err := reloadedNode.Encode((*legacyConfig)(reloaded)); err != nil {
				return err
			}
		}
		if !sameCredentialList(&reloadedNode, expected, family.old) {
			return fmt.Errorf("cannot save %s safely: the file would not load back as the list you saved", family.old)
		}
	}
	return nil
}

// sameCredentialList compares one list of two encoded configs, ignoring what pruning
// would not write anyway: an empty block and an absent one are the same setting.
func sameCredentialList(a, b *yaml.Node, key string) bool {
	list := func(root *yaml.Node) *yaml.Node {
		index := findMapKeyIndex(root, key)
		if index < 0 || len(root.Content[index+1].Content) == 0 {
			return nil
		}
		pruned := deepCopyNode(root.Content[index+1])
		pruneKnownDefaultsInNewNode([]string{key}, pruned)
		return pruned
	}
	left, right := list(a), list(b)
	if left == nil || right == nil {
		return left == right
	}
	return nodesEquivalent(left, right)
}

// verifyPatchedConfig fails closed: the bytes about to be written must parse
// and load as a valid configuration.
func verifyPatchedConfig(updated []byte, documents int) (*Config, error) {
	closed, err := decodeConfigStream(updated)
	if err != nil {
		return nil, fmt.Errorf("patched config is not valid YAML: %w", err)
	}
	if len(closed) != documents {
		return nil, fmt.Errorf("save changed the number of config documents")
	}
	reloaded, err := ParseConfigBytes(updated)
	if err != nil {
		return nil, fmt.Errorf("patched config does not load: %w", err)
	}
	return reloaded, nil
}

type configPatcher struct {
	root  *yaml.Node
	v8    bool
	after *yaml.Node
	err   error
}

// diff walks the before/after trees of the effective config and applies each
// difference to the file. Paths are in the legacy (flat) spelling.
func (p *configPatcher) diff(before, after *yaml.Node, path []string) error {
	if before.Kind == yaml.MappingNode && after.Kind == yaml.MappingNode && !isPluginConfigLeaf(path) && !hasDottedKey(before, after) {
		for i := 0; i+1 < len(after.Content); i += 2 {
			key, value := after.Content[i], after.Content[i+1]
			childPath := appendPath(path, key.Value)
			index := findMapKeyIndex(before, key.Value)
			if index < 0 {
				if err := p.put(childPath, value, nil); err != nil {
					return err
				}
				continue
			}
			if err := p.diff(before.Content[index+1], value, childPath); err != nil {
				return err
			}
		}
		for i := 0; i+1 < len(before.Content); i += 2 {
			key := before.Content[i]
			if findMapKeyIndex(after, key.Value) < 0 {
				p.removeOrReset(appendPath(path, key.Value), before.Content[i+1])
			}
		}
		return nil
	}
	if nodesEquivalent(before, after) {
		return nil
	}
	if len(path) == 0 {
		return fmt.Errorf("config root changed kind")
	}
	return p.put(path, after, before)
}

// hasDottedKey reports mappings with a key containing a dot (gjson paths in payload
// params, model names). Those cannot be addressed with dotted file paths, so the
// whole mapping is patched in place as one unit instead.
func hasDottedKey(nodes ...*yaml.Node) bool {
	for _, node := range nodes {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if strings.Contains(node.Content[i].Value, ".") {
				return true
			}
		}
	}
	return false
}

// isPluginConfigLeaf stops recursion below plugins.configs.<id>: plugin-owned
// configuration is opaque, so it is replaced as one unit when it changes.
func isPluginConfigLeaf(path []string) bool {
	return len(path) == 3 && path[0] == "plugins" && path[1] == "configs"
}

// put writes value at the legacy path. previous is the effective value before
// the change (nil when the key did not exist), which tells a deliberate edit of
// a loader-filled default apart from a bare in-memory zero.
func (p *configPatcher) put(path []string, value, previous *yaml.Node) error {
	if handled, err := p.putCredentialFamily(path, value, previous); handled || err != nil {
		return err
	}
	// A schema block has no location of its own in a v8 file, only its fields do.
	if value.Kind == yaml.MappingNode && isV8Block(path) {
		block := deepCopyNode(value)
		pruneKnownDefaultsInNewNode(path, block)
		for i := 0; i+1 < len(block.Content); i += 2 {
			if err := p.put(appendPath(path, block.Content[i].Value), block.Content[i+1], nil); err != nil {
				return err
			}
		}
		return nil
	}
	location := p.locate(path)
	candidate := deepCopyNode(value)
	if target := yamlPath(p.root, location); target != nil && !(location == "api-keys" && target.Kind == yaml.MappingNode) {
		return p.replaceKeepingComments(target, candidate, previous, path)
	}
	// A brand-new key is written only when it differs from the loader's default, so
	// keys the file never carried stay out of it.
	if candidate.Kind == yaml.MappingNode || candidate.Kind == yaml.SequenceNode {
		pruneKnownDefaultsInNewNode(path, candidate)
		if len(candidate.Content) == 0 && !isPointerField(path) {
			return nil
		}
	} else if !isExplicitBool(candidate) && !changesNonZeroDefault(path, previous, candidate) && isKnownDefaultValue(path, candidate) {
		return nil
	}
	setYAMLPath(p.root, location, candidate)
	if strings.Join(path, ".") == disablePrivateRemoteIPsPath {
		// The loader rejects both names together. The new one goes in first so
		// removing the old one does not prune the block.
		deleteYAMLPath(p.root, allowPrivateRemoteIPsPath)
	}
	return nil
}

// isV8Block reports a schema struct whose fields are remapped by the v8 layout.
func isV8Block(path []string) bool {
	joined := strings.Join(path, ".")
	return slices.ContainsFunc(v8StructPaths, func(block configPath) bool { return block.old == joined })
}

// isExplicitBool reports booleans, which the diff only emits when the value
// really changed; false is a meaningful override of a true default.
func isExplicitBool(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Tag == "!!bool"
}

// removeOrReset deletes a key that left the config. A plain bool omitted
// because it became false must be written as false instead: deleting it would
// revive a true default on the next load.
func (p *configPatcher) removeOrReset(path []string, previous *yaml.Node) {
	// A map with dotted keys cannot be addressed field by field, so it goes whole.
	if previous.Kind == yaml.MappingNode && len(previous.Content) > 0 && !isPluginConfigLeaf(path) && !hasDottedKey(previous) {
		// Remove field by field so keys unknown to the schema survive.
		for i := 0; i+1 < len(previous.Content); i += 2 {
			p.removeOrReset(appendPath(path, previous.Content[i].Value), previous.Content[i+1])
		}
		return
	}
	if isExplicitBool(previous) && previous.Value == "true" && isPlainBoolField(path) {
		_ = p.put(path, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}, previous)
		return
	}
	p.remove(path)
}

func isPlainBoolField(path []string) bool {
	indexes, ok := v8FieldIndexes[strings.Join(path, ".")]
	if !ok {
		return false
	}
	field, err := reflect.ValueOf(Config{}).FieldByIndexErr(indexes)
	return err == nil && field.Kind() == reflect.Bool
}

func (p *configPatcher) remove(path []string) {
	if p.removeCredentialFamily(path) {
		return
	}
	setting := strings.Split(v8Setting(strings.Join(path, ".")), ".")
	winner := p.locate(setting)
	protected := make(map[string]bool)
	for i := 1; i < len(path); i++ {
		if path[0] != "plugins" && nodeAtPath(p.after, path[:i]) != nil {
			protected[p.locate(path[:i])] = true
		}
	}
	if len(path) > 1 && explicitEmptyMapRoots[path[0]] {
		protected[p.locate(path[:1])] = true
	}
	deleteKeepingProtected(p.root, strings.Split(p.locate(path), "."), "", protected)
	// Once the winning spelling is gone the loader reads the next one, so drop those too.
	if legacyPath(p.root, winner) != nil {
		return
	}
	for next := p.locate(setting); legacyPath(p.root, next) != nil; next = p.locate(setting) {
		deleteYAMLPath(p.root, next)
	}
}

// explicitEmptyMapRoots are maps where an empty value is a setting of its own:
// it shadows rules a file or a later legacy edit would otherwise supply.
var explicitEmptyMapRoots = map[string]bool{
	"oauth-excluded-models": true, "oauth-model-alias": true,
	"oauth-request-scoped-errors": true, "oauth-settings": true,
}

func nodeAtPath(root *yaml.Node, path []string) *yaml.Node {
	node := root
	for _, key := range path {
		if node.Kind != yaml.MappingNode {
			return nil
		}
		index := findMapKeyIndex(node, key)
		if index < 0 {
			return nil
		}
		node = node.Content[index+1]
	}
	return node
}

// deleteKeepingProtected removes a key and any parents it leaves empty, except
// parents the requested state still contains (an explicit empty map is a setting).
func deleteKeepingProtected(node *yaml.Node, parts []string, prefix string, protected map[string]bool) bool {
	index := findMapKeyIndex(node, parts[0])
	if index < 0 {
		return false
	}
	location := parts[0]
	if prefix != "" {
		location = prefix + "." + parts[0]
	}
	if len(parts) > 1 {
		child := node.Content[index+1]
		if !deleteKeepingProtected(child, parts[1:], location, protected) {
			return false
		}
		if len(child.Content) != 0 || protected[location] {
			return true
		}
	}
	node.Content = append(node.Content[:index], node.Content[index+2:]...)
	return true
}

// locate returns where a legacy path lives in this file. A key that already
// exists at its legacy spelling stays there; otherwise v8 files use the v8 path.
func (p *configPatcher) locate(path []string) string {
	return p.canonicalCase(p.locateExact(path))
}

// canonicalCase resolves each segment against the file's own spelling when it differs only by case
// (the loader lowercases channel names such as Codex).
func (p *configPatcher) canonicalCase(location string) string {
	parts := strings.Split(location, ".")
	depth := channelKeyDepth(parts)
	if depth < 0 {
		return location
	}
	node := p.root
	for i := 0; i <= depth && i < len(parts); i++ {
		if node == nil || node.Kind != yaml.MappingNode {
			break
		}
		index := findMapKeyIndex(node, parts[i])
		if i == depth {
			variants := 0
			for k := 0; k+1 < len(node.Content); k += 2 {
				if strings.EqualFold(node.Content[k].Value, parts[i]) {
					variants++
				}
			}
			if variants > 1 {
				if p.err == nil {
					p.err = fmt.Errorf("the file holds %q in several letter cases, which the server merges; keep one spelling before editing it", parts[i])
				}
				return location
			}
		}
		if index < 0 && i == depth {
			match := -1
			for k := 0; k+1 < len(node.Content); k += 2 {
				if strings.EqualFold(node.Content[k].Value, parts[i]) {
					if match >= 0 {
						if p.err == nil {
							p.err = fmt.Errorf("the file holds %q in several letter cases, which the server merges; keep one spelling before editing it", parts[i])
						}
						return location
					}
					match = k
				}
			}
			if match >= 0 {
				parts[i] = node.Content[match].Value
			}
			break
		}
		if index < 0 {
			break
		}
		node = node.Content[index+1]
	}
	return strings.Join(parts, ".")
}

// channelKeyDepth returns the index of the channel segment in a path under a
// channel-keyed map (oauth-model-alias.<channel>, oauth.model-alias.<channel>, ...), or -1.
// Only those segments are matched case-insensitively, because the loader lowercases them.
func channelKeyDepth(parts []string) int {
	switch {
	case len(parts) >= 2 && channelMaps[parts[0]]:
		return 1
	case len(parts) >= 3 && parts[0] == "oauth" && channelMaps["oauth-"+parts[1]]:
		return 2
	}
	return -1
}

var channelMaps = map[string]bool{
	"oauth-model-alias": true, "oauth-excluded-models": true,
	"oauth-request-scoped-errors": true, "oauth-settings": true,
}

func (p *configPatcher) locateExact(path []string) string {
	legacy := strings.Join(path, ".")
	// The loader picks a spelling per setting, and a map setting hides its other
	// spellings whole, so sub-keys follow wherever the setting is read from.
	setting := v8Setting(legacy)
	rest := strings.TrimPrefix(legacy, setting)
	// Same precedence the loader applies: the v8 spelling wins over aliases, which win over the legacy one.
	mapped := p.v8Spelling(setting)
	if legacyPath(p.root, mapped) != nil {
		return mapped + rest
	}
	for _, alias := range v8Aliases {
		if alias.current == mapped && yamlPath(p.root, alias.old) != nil {
			return alias.old + rest
		}
	}
	if !p.v8 || legacyPath(p.root, setting) != nil {
		return legacy
	}
	return mapped + rest
}

// v8Setting returns the schema leaf that covers a legacy path, or the path itself.
func v8Setting(path string) string {
	for _, candidate := range v8Paths {
		if strings.HasPrefix(path, candidate.old+".") {
			return candidate.old
		}
	}
	return path
}

// v8Spelling maps a legacy flat path to the v8 location using the longest matching prefix.
func (p *configPatcher) v8Spelling(legacy string) string {
	best := -1
	for i, candidate := range v8Paths {
		if candidate.old == legacy || strings.HasPrefix(legacy, candidate.old+".") {
			if best < 0 || len(candidate.old) > len(v8Paths[best].old) {
				best = i
			}
		}
	}
	if best < 0 {
		return legacy
	}
	return v8Paths[best].current + strings.TrimPrefix(legacy, v8Paths[best].old)
}

func (p *configPatcher) credentialFamily(path []string) (configPath, bool) {
	if len(path) != 1 {
		return configPath{}, false
	}
	for _, family := range v8KeyFamilies {
		if family.old != path[0] {
			continue
		}
		grouped := yamlPath(p.root, "api-keys."+family.current) != nil
		if grouped || (p.v8 && yamlPath(p.root, family.old) == nil) {
			return family, true
		}
	}
	return configPath{}, false
}

// putCredentialFamily applies a changed credential list to a grouped v8 family.
// Groups and keys are edited in place and rearranged by moving their existing
// nodes, so unknown keys, comments and group names survive reordering, splitting
// a shared group and removals. A family that is not in the file yet is created.
func (p *configPatcher) putCredentialFamily(path []string, value, previous *yaml.Node) (bool, error) {
	family, ok := p.credentialFamily(path)
	if !ok {
		return false, nil
	}
	target := yamlPath(p.root, "api-keys."+family.current)
	if target != nil && value.Kind == yaml.SequenceNode && !(target.Kind == yaml.ScalarNode && target.Tag == "!!null") {
		if target.Kind != yaml.SequenceNode {
			return false, fmt.Errorf("cannot edit api-keys.%s safely: it is not a list", family.current)
		}
		work := deepCopyNode(target)
		if err := patchGroupedFamily(work, family, previous, value); err != nil {
			return false, err
		}
		*target = *work
		return true, nil
	}
	flat := deepCopyNode(value)
	pruneKnownDefaultsInNewNode([]string{family.old}, flat)
	setYAMLPath(p.root, "api-keys."+family.current, GroupLegacyKeys(flat, family.current))
	return true, nil
}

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
// the effective flat list the file produced. It refuses, leaving groups
// unspecified, when the file holds credentials the loader dropped, because then
// the flat entries cannot be matched to file nodes.
func patchGroupedFamily(groups *yaml.Node, family configPath, before, after *yaml.Node) error {
	provider := family.current
	refuse := func(reason string) error {
		return fmt.Errorf("cannot edit api-keys.%s safely: %s; fix it in the file first", provider, reason)
	}
	if before == nil || before.Kind != yaml.SequenceNode {
		before = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	}
	openAI := provider == "openai-compatibility"
	var owners []groupedOwner
	var emptyGroups []*yaml.Node
	for _, group := range groups.Content {
		keys := yamlPath(group, "keys")
		if group.Kind != yaml.MappingNode || keys == nil || keys.Kind != yaml.SequenceNode {
			return refuse("a group has no list of keys")
		}
		if openAI {
			owners = append(owners, groupedOwner{group: group})
			continue
		}
		if len(keys.Content) == 0 {
			emptyGroups = append(emptyGroups, group)
		}
		for _, key := range keys.Content {
			owners = append(owners, groupedOwner{group: group, key: key})
		}
	}
	if len(owners) != len(before.Content) {
		return refuse("the file holds credentials the server does not load")
	}
	namer := newGroupNamer(groups)
	existingGroups := len(groups.Content)

	pair, used := pairGroupedEntries(before.Content, after.Content)
	if !openAI {
		var err error
		if before, err = adoptSharedBaseURLs(owners, pair, before, after, family.old); err != nil {
			return err
		}
	}
	for i, j := range pair {
		if j < 0 || nodesEquivalent(before.Content[j], after.Content[i]) {
			continue
		}
		if err := patchGroupedEntry(owners, used, j, family, before.Content[j], after.Content[i], namer); err != nil {
			return err
		}
	}
	rebuilt := rebuildGroupedFamily(owners, pair, after, provider, family.old, namer, existingGroups)
	groups.Content = append(rebuilt, emptyGroups...)
	return nil
}

// adoptSharedBaseURLs edits a group's own base-url when every surviving key of
// that group moves to the same new one, instead of splitting each key off. It
// returns before with those keys' base-url brought in line, so they read as unchanged.
func adoptSharedBaseURLs(owners []groupedOwner, pair []int, before, after *yaml.Node, legacy string) (*yaml.Node, error) {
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
	baseURL := func(entry *yaml.Node) *yaml.Node {
		if index := findMapKeyIndex(entry, "base-url"); index >= 0 {
			return entry.Content[index+1]
		}
		return nil
	}
	adopted := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: append([]*yaml.Node(nil), before.Content...)}
	for _, group := range order {
		list := members[group]
		if len(list) < 2 {
			continue
		}
		wanted, previous := baseURL(after.Content[list[0].wanted]), baseURL(before.Content[list[0].previous])
		if wanted == nil || previous == nil || nodesEquivalent(wanted, previous) || vanishesWhenAdded([]string{legacy, "base-url"}, wanted) {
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
		if err := applyWantedFields(group, onlyBaseURL(wanted), onlyBaseURL(previous), []string{legacy}); err != nil {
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

// pairGroupedEntries pairs each wanted entry with a previous one: equal entries
// first, then entries with the same identity, then edited entries between two
// matched neighbours. Among identical candidates the one in list order wins.
func pairGroupedEntries(before, after []*yaml.Node) ([]int, []bool) {
	used := make([]bool, len(before))
	pair := make([]int, len(after))
	for i := range pair {
		pair[i] = -1
	}
	pass := func(matches func(old, wanted *yaml.Node) bool) {
		for i, wanted := range after {
			if pair[i] >= 0 {
				continue
			}
			if j := pickInOrder(len(before), used, precedingPair(pair, i), func(j int) bool { return matches(before[j], wanted) }); j >= 0 {
				pair[i], used[j] = j, true
			}
		}
	}
	pass(nodesEquivalent)
	pass(func(old, wanted *yaml.Node) bool {
		id := explicitElementIdentity(wanted)
		return id != "" && explicitElementIdentity(old) == id
	})
	zipUnmatchedGaps(pair, used, len(before))
	return pair, used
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
	index := findMapKeyIndex(keyNode, field)
	return index >= 0 && keyNode.Content[index+1].Tag != "!!null"
}

// clearsWithEmptyString lists the fields whose empty string loads as cleared.
func clearsWithEmptyString(field string) bool { return field == "prefix" || field == "proxy-url" }

func isGroupLevelField(provider, field string) bool {
	return field == "base-url" || IsAllowedV8GroupField(provider, field)
}

// needsOwnGroup reports whether editing one key of a shared group can only be
// expressed by moving that key into a group of its own.
func needsOwnGroup(provider, legacy string, group, keyNode, before, after *yaml.Node) bool {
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
		if field == "connection-pool" && yamlPath(group, "connection-pool") != nil || vanishesWhenAdded([]string{legacy, field}, after.Content[i+1]) {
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

// vanishesWhenAdded reports a value that pruning would not write as a new key.
func vanishesWhenAdded(path []string, value *yaml.Node) bool {
	pruned := deepCopyNode(value)
	pruneKnownDefaultsInNewNode(path, pruned)
	return isKnownDefaultValue(path, pruned) || !nodesEquivalent(pruned, value)
}

// patchGroupedEntry applies the change of one flat entry (owners[j]) to its group
// and key nodes. A key that shares its group with surviving siblings and needs a
// group-level change is first moved into a copy of its group.
func patchGroupedEntry(owners []groupedOwner, alive []bool, j int, family configPath, before, after *yaml.Node, namer *groupNamer) error {
	provider := family.current
	owner := &owners[j]
	if owner.key == nil {
		wanted, known := deepCopyNode(after), deepCopyNode(before)
		for _, node := range []*yaml.Node{wanted, known} {
			if i := findMapKeyIndex(node, "api-key-entries"); i >= 0 {
				node.Content[i].Value = "keys"
			}
		}
		if err := patchMappingKnown(owner.group, wanted, known, []string{family.old}); err != nil {
			return err
		}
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
	if !single && needsOwnGroup(provider, family.old, owner.group, owner.key, before, after) {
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
		var previousValue *yaml.Node
		if index := findMapKeyIndex(before, field); index >= 0 {
			previousValue = before.Content[index+1]
		}
		if previousValue != nil && nodesEquivalent(previousValue, after.Content[i+1]) {
			continue
		}
		if field == "connection-pool" && hasOverride(field) {
			if err := patchOverriddenConnectionPool(group, keyNode, previousValue, after.Content[i+1], family.old); err != nil {
				return err
			}
			continue
		}
		pair := func(value *yaml.Node) *yaml.Node {
			return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{after.Content[i], value}}
		}
		target := group
		switch {
		case hasOverride(field):
			// The key's own override is what the server reads; edit that one.
			target = keyNode
		case single:
		default:
			target = keyNode
		}
		var knownPair *yaml.Node
		if previousValue != nil {
			knownPair = pair(previousValue)
		}
		if err := applyWantedFields(target, pair(after.Content[i+1]), knownPair, []string{family.old}); err != nil {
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
	return patchMappingKnown(keyNode, wanted, known, []string{family.old})
}

// patchOverriddenConnectionPool makes group block merged with the key's override
// equal wanted. The group belongs to this key alone, so a sub-field that wanted no
// longer has is deleted from both blocks and a changed one is written to the override.
func patchOverriddenConnectionPool(group, keyNode, previous, wanted *yaml.Node, legacy string) error {
	override := yamlPath(keyNode, "connection-pool")
	if override == nil || override.Kind != yaml.MappingNode || wanted.Kind != yaml.MappingNode {
		return fmt.Errorf("cannot edit connection-pool safely: unexpected layout")
	}
	for _, block := range []*yaml.Node{yamlPath(group, "connection-pool"), override} {
		if block == nil || block.Kind != yaml.MappingNode {
			continue
		}
		for k := 0; k+1 < len(block.Content); {
			if findMapKeyIndex(wanted, block.Content[k].Value) < 0 {
				block.Content = append(block.Content[:k], block.Content[k+2:]...)
				continue
			}
			k += 2
		}
	}
	return applyWantedFields(override, wanted, previous, []string{legacy, "connection-pool"})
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
func rebuildGroupedFamily(owners []groupedOwner, pair []int, after *yaml.Node, provider, legacy string, namer *groupNamer, existingGroups int) []*yaml.Node {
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
		pruneKnownDefaultsInNewNode([]string{legacy}, flat)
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

func (p *configPatcher) removeCredentialFamily(path []string) bool {
	family, ok := p.credentialFamily(path)
	if !ok {
		return false
	}
	deleteYAMLPath(p.root, "api-keys."+family.current)
	return true
}

// zeroMeansDisabled lists settings whose documented zero value switches a
// non-zero default off. Elsewhere a zero beside a non-zero default is treated as
// an unset field of a bare in-memory config.
var zeroMeansDisabled = map[string]bool{
	"error-logs-max-files": true, "logs-max-total-size-mb": true,
	"credential-in-flight.max-details": true,
}

// changesNonZeroDefault reports a scalar the loader had filled with a non-zero
// value that the caller now sets to zero (for example error-logs-max-files: 0).
func changesNonZeroDefault(path []string, previous, candidate *yaml.Node) bool {
	return zeroMeansDisabled[strings.Join(path, ".")] && previous != nil && previous.Kind == yaml.ScalarNode && candidate.Kind == yaml.ScalarNode &&
		!isZeroValueNode(path, previous) && isZeroValueNode(path, candidate)
}

// replaceKeepingComments swaps in the new value while the key's comments,
// the value's comments and (for scalars) the quoting style survive.
func (p *configPatcher) replaceKeepingComments(dst, src, previous *yaml.Node, path []string) error {
	if src.Kind == yaml.SequenceNode && dst.Kind == yaml.SequenceNode {
		if previous == nil || previous.Kind != yaml.SequenceNode {
			// The loader produced nothing from this list (every entry was dropped).
			previous = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		}
		handled, err := patchMappingSequence(dst, src, previous, path)
		if err != nil || handled {
			return err
		}
		mergeNodePreserve(dst, src, path)
		return nil
	}
	if src.Kind == yaml.MappingNode && dst.Kind == yaml.MappingNode {
		if previous == nil || previous.Kind != yaml.MappingNode {
			// The loader produced nothing from this mapping, so no key in the file is known to it.
			previous = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		if len(path) == 1 && channelMaps[path[0]] {
			previous = deepCopyNode(previous)
			if err := adoptChannelCase(dst, src, previous); err != nil {
				return err
			}
		}
		return patchMappingKnown(dst, src, previous, path)
	}
	head, line, foot, style := dst.HeadComment, dst.LineComment, dst.FootComment, dst.Style
	if src.Kind == yaml.MappingNode || src.Kind == yaml.SequenceNode {
		pruneKnownDefaultsInNewNode(path, src)
	}
	*dst = *src
	dst.HeadComment, dst.LineComment, dst.FootComment = head, line, foot
	if src.Kind == yaml.ScalarNode && src.Tag == "!!str" && style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
		dst.Style = style
	}
	return nil
}

// adoptChannelCase respells the channel keys of a whole-map edit the way the file
// writes them, since the loader reads a channel in any letter case. A channel the
// file spells several ways may stay as it is but cannot be changed.
func adoptChannelCase(file, wanted, known *yaml.Node) error {
	spellings := make(map[string][]string)
	for i := 0; i+1 < len(file.Content); i += 2 {
		name := file.Content[i].Value
		spellings[strings.ToLower(name)] = append(spellings[strings.ToLower(name)], name)
	}
	for channel, names := range spellings {
		want, had := findMapKeyIndex(wanted, channel), findMapKeyIndex(known, channel)
		if len(names) == 1 {
			if want >= 0 {
				wanted.Content[want].Value = names[0]
			}
			if had >= 0 {
				known.Content[had].Value = names[0]
			}
			continue
		}
		if (want < 0) != (had < 0) || (want >= 0 && !nodesEquivalent(wanted.Content[want+1], known.Content[had+1])) {
			return fmt.Errorf("the file holds %q in several letter cases, which the server merges; keep one spelling before editing it", channel)
		}
	}
	return nil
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
func patchMappingSequence(dst, src, previous *yaml.Node, path []string) (bool, error) {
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
		return false, fmt.Errorf("cannot edit %s safely: the file holds entries the server does not load (or lists them in another order); fix or remove them in the file first", strings.Join(path, "."))
	}
	// Pair each wanted entry with a previous effective entry: equal first, then by
	// identity, then by position when the list is only edited in place.
	usedPrevious := make([]bool, len(previous.Content))
	pair := make([]int, len(src.Content))
	for i := range pair {
		pair[i] = -1
	}
	for i, wanted := range src.Content {
		if j := pickInOrder(len(previous.Content), usedPrevious, precedingPair(pair, i), func(j int) bool { return nodesEquivalent(previous.Content[j], wanted) }); j >= 0 {
			pair[i], usedPrevious[j] = j, true
		}
	}
	for i, wanted := range src.Content {
		id := explicitElementIdentity(wanted)
		if pair[i] >= 0 || id == "" {
			continue
		}
		if j := pickInOrder(len(previous.Content), usedPrevious, precedingPair(pair, i), func(j int) bool { return explicitElementIdentity(previous.Content[j]) == id }); j >= 0 {
			pair[i], usedPrevious[j] = j, true
		}
	}
	// Entries between two matched neighbours that are unmatched on both sides, in equal
	// number, are the same entries edited (an identifying field changed): pair them in order.
	zipUnmatchedGaps(pair, usedPrevious, len(previous.Content))
	// An entry whose paired identity changed (an alias renamed) still has one unique
	// counterpart that shares its primary field; pair those when unambiguous on both sides.
	for i, wanted := range src.Content {
		primary := primaryElementIdentity(wanted)
		if pair[i] >= 0 || primary == "" {
			continue
		}
		candidate, candidates, competitors := -1, 0, 0
		for j, old := range previous.Content {
			if !usedPrevious[j] && primaryElementIdentity(old) == primary {
				candidate = j
				candidates++
			}
		}
		for k, other := range src.Content {
			if pair[k] < 0 && primaryElementIdentity(other) == primary {
				competitors++
			}
		}
		if candidates == 1 && competitors == 1 {
			pair[i], usedPrevious[candidate] = candidate, true
		}
	}
	for i, j := range pair {
		if j >= 0 && !nodesEquivalent(previous.Content[j], src.Content[i]) {
			if err := patchMappingKnown(fileFor[j], src.Content[i], previous.Content[j], path); err != nil {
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
		pruneKnownDefaultsInNewNode(path, fresh)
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
	return reflect.DeepEqual(left, right)
}

// patchMappingKnown merges wanted into element. A key missing from wanted is
// removed only when known (the previous effective mapping) had it, so keys the
// schema does not know survive; nested mappings follow the same rule.
func patchMappingKnown(element, wanted, known *yaml.Node, path []string) error {
	if err := applyWantedFields(element, wanted, known, path); err != nil {
		return err
	}
	removeVanishedKnownKeys(element, wanted, known)
	return nil
}

// applyWantedFields writes every field of wanted into element without removing anything.
func applyWantedFields(element, wanted, known *yaml.Node, path []string) error {
	for k := 0; k+1 < len(wanted.Content); k += 2 {
		key := wanted.Content[k]
		childPath := appendPath(path, key.Value)
		index := findMapKeyIndex(element, key.Value)
		var knownChild *yaml.Node
		if known != nil && known.Kind == yaml.MappingNode {
			if knownIndex := findMapKeyIndex(known, key.Value); knownIndex >= 0 {
				knownChild = known.Content[knownIndex+1]
			}
		}
		// An unchanged value keeps the file's own text, even when the loader normalizes it
		// and even when it is a default the loader filled in.
		if knownChild != nil && nodesEquivalent(knownChild, wanted.Content[k+1]) {
			continue
		}
		if index < 0 {
			value := deepCopyNode(wanted.Content[k+1])
			pruneKnownDefaultsInNewNode(childPath, value)
			if !isKnownDefaultValue(childPath, value) {
				element.Content = append(element.Content, deepCopyNode(key), value)
			}
			continue
		}
		current, desired := element.Content[index+1], wanted.Content[k+1]
		if current.Kind == yaml.MappingNode && desired.Kind == yaml.MappingNode {
			if err := patchMappingKnown(current, desired, knownChild, childPath); err != nil {
				return err
			}
			continue
		}
		if current.Kind == yaml.SequenceNode && desired.Kind == yaml.SequenceNode {
			previousList := knownChild
			if previousList == nil || previousList.Kind != yaml.SequenceNode {
				previousList = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			}
			handled, err := patchMappingSequence(current, desired, previousList, childPath)
			if err != nil {
				return err
			}
			if handled {
				continue
			}
		}
		mergeNodePreserve(current, desired, childPath)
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
