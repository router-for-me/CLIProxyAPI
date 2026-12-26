package config

import (
	"bytes"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"
)

// renderConfigDocument produces the bytes for desired by editing only the byte
// ranges of base that differ. Every byte outside an edited range, including
// blank lines, comment spacing and later YAML documents, is preserved. Cases the
// splicer cannot express safely re-render the nearest enclosing entry; anchors,
// aliases and merge keys that change fall back to re-encoding the document.
// Migrating a legacy layout to v8 restructures most of the file, so it is
// re-encoded once instead.
func renderConfigDocument(base []byte, desired *yaml.Node) ([]byte, error) {
	docs, err := decodeConfigStream(base)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("empty config")
	}
	if isLayoutMigration(docs[0], desired) {
		return encodeRestyled(base, docs, desired)
	}
	spliced, errSplice := spliceConfigDocument(base, docs, desired)
	if errSplice == nil {
		return spliced, nil
	}
	spliceFallbackCount.Add(1)
	return encodeRestyled(base, docs, desired)
}

func encodeRestyled(base []byte, docs []*yaml.Node, desired *yaml.Node) ([]byte, error) {
	restyled := deepCopyNode(desired)
	normalizeRequestStyles(restyled)
	spellOutNulls(restyled)
	out, err := encodeConfigDocument(restyled, base, docs)
	if err != nil {
		return nil, err
	}
	if usesAnchors(desired) {
		return out, nil
	}
	check, err := decodeConfigStream(out)
	if err != nil || len(check) != len(docs) || !nodesEquivalent(check[0], desired) {
		return nil, fmt.Errorf("re-encoded config differs from the desired document")
	}
	return out, nil
}

// usesAnchors reports an anchor or alias, whose meaning depends on where the text puts them.
func usesAnchors(node *yaml.Node) bool {
	if node.Kind == yaml.AliasNode || node.Anchor != "" {
		return true
	}
	for _, child := range node.Content {
		if usesAnchors(child) {
			return true
		}
	}
	return false
}

// spellOutNulls writes an empty null as the word null: the encoder would quote an empty
// plain scalar and turn the null into an empty string.
func spellOutNulls(node *yaml.Node) {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" && node.Value == "" && node.Style == 0 {
		node.Value = "null"
	}
	for _, child := range node.Content {
		spellOutNulls(child)
	}
}

// isLayoutMigration reports a document that is a legacy layout now and a v8 layout after the edit.
func isLayoutMigration(pristine, desired *yaml.Node) bool {
	if pristine == nil || desired == nil || len(pristine.Content) != 1 || len(desired.Content) != 1 {
		return false
	}
	return !IsV8ConfigLayout(pristine.Content[0]) && IsV8ConfigLayout(desired.Content[0])
}

// spliceFallbackCount lets tests assert that a change was spliced and not re-encoded.
var spliceFallbackCount atomic.Int64

// ClearConfigNodePositions forgets source positions so a node parsed from
// another text is never matched against the config file's byte ranges.
func ClearConfigNodePositions(node *yaml.Node) {
	if node == nil {
		return
	}
	node.Line, node.Column = 0, 0
	for _, child := range node.Content {
		ClearConfigNodePositions(child)
	}
}

type spliceEdit struct {
	start, end int
	text       string
	// render produces text once every edit is queued: whether a source line is
	// still in the file decides how a moved node is written.
	render func() (string, error)
	// wholeLines marks an edit that removes or rewrites entire source lines.
	wholeLines bool
	// widen marks a pure deletion that may also take the blank lines around it.
	widen bool
}

type errSpliceEscalate struct{ reason string }

func (e errSpliceEscalate) Error() string { return "splice escalated: " + e.reason }

type errSpliceFallback struct{ reason string }

func (e errSpliceFallback) Error() string { return "splice fallback: " + e.reason }

type sourceLine struct {
	start, end, next int
}

// spliceState is shared by a splicer and the splicers that edit a moved copy of one of its entries.
type spliceState struct {
	// items are the sequence items of the source document by position.
	items map[[2]int]*yaml.Node
	// comments holds the comment text of every source line ("" when it has none).
	comments []string
	// vacated lines are removed or rewritten by an edit; claimed lines were copied elsewhere verbatim.
	vacated, claimed []bool
	// written counts the comment lines the save writes besides the ones kept in place.
	written map[string]int
	// keptComment marks rewritten lines whose trailing comment is put back by the rewrite.
	keptComment map[int]bool
	// parent and the line range [lo, hi) are set on the record of a moved copy: its own
	// arrays cover the copy's lines and every other line is answered by the parent.
	parent *spliceState
	lo, hi int
}

func (st *spliceState) own(line int) bool {
	return st.parent == nil || (line >= st.lo && line < st.hi)
}

func (st *spliceState) isVacated(line int) bool {
	if st.own(line) {
		return st.vacated[line]
	}
	return st.parent.isVacated(line)
}

func (st *spliceState) isClaimed(line int) bool {
	if st.own(line) {
		return st.claimed[line]
	}
	return st.parent.isClaimed(line)
}

func (st *spliceState) setClaimed(line int) {
	if st.own(line) {
		st.claimed[line] = true
		return
	}
	st.parent.setClaimed(line)
}

type splicer struct {
	src     string
	lines   []sourceLine
	docEnd  int
	edits   []spliceEdit
	state   *spliceState
	noWiden bool
}

func spliceConfigDocument(base []byte, docs []*yaml.Node, desired *yaml.Node) ([]byte, error) {
	view := base
	encoded := configUTF16Encoding(base)
	if encoded != nil {
		var err error
		if view, err = encoded.NewDecoder().Bytes(base); err != nil {
			return nil, err
		}
	}
	full := view
	bom := bytes.HasPrefix(view, []byte("\xef\xbb\xbf"))
	if bom {
		view = view[3:]
	}
	if desired == nil || desired.Kind != yaml.DocumentNode || len(desired.Content) != 1 || len(docs[0].Content) != 1 {
		return nil, errSpliceFallback{"unexpected document shape"}
	}
	suffix := documentSuffixUTF8(full, docs)
	s := &splicer{src: string(view), docEnd: len(view) - len(suffix)}
	s.indexLines()
	finalBreak := ""
	if len(suffix) == 0 && len(view) > 0 && view[len(view)-1] != '\n' {
		finalBreak = s.newline()
		s.src += finalBreak
		s.docEnd = len(s.src)
		s.indexLines()
	}
	s.state = newSpliceState(s, docs[0])
	if err := s.diffNode(docs[0].Content[0], desired.Content[0], true); err != nil {
		return nil, err
	}
	out, err := s.apply()
	if err != nil {
		return nil, errSpliceFallback{err.Error()}
	}
	out = strings.TrimSuffix(out, finalBreak)
	if err = s.verifyComments(out); err != nil {
		return nil, err
	}
	result := []byte(out)
	if bom {
		result = append([]byte("\xef\xbb\xbf"), result...)
	}
	check, err := decodeConfigStream(result)
	if err != nil {
		return nil, errSpliceFallback{"spliced text does not parse: " + err.Error()}
	}
	if len(check) != len(docs) || !nodesEquivalent(check[0], desired) {
		return nil, errSpliceFallback{"spliced text differs from the desired document"}
	}
	if encoded != nil {
		return encoded.NewEncoder().Bytes(result)
	}
	return result, nil
}

func newSpliceState(s *splicer, doc *yaml.Node) *spliceState {
	texts := make([]string, len(s.lines))
	for i := range s.lines {
		texts[i] = s.text(i)
	}
	state := &spliceState{
		items:    map[[2]int]*yaml.Node{},
		comments: commentIndex(texts),
		vacated:  make([]bool, len(s.lines)),
		claimed:  make([]bool, len(s.lines)),
		written:  map[string]int{},

		keptComment: map[int]bool{},
	}
	var walk func(node *yaml.Node)
	walk = func(node *yaml.Node) {
		for _, child := range node.Content {
			if node.Kind == yaml.SequenceNode && child.Line > 0 {
				state.items[[2]int{child.Line, child.Column}] = child
			}
			walk(child)
		}
	}
	walk(doc)
	return state
}

// child returns a splicer that edits a moved copy of an entry. It reads the same source,
// but the lines its edits remove or move are the copy's own, so it keeps its own record.
func (s *splicer) child(firstLine, endLine int) *splicer {
	state := &spliceState{
		parent:   s.state,
		lo:       firstLine,
		hi:       endLine,
		items:    s.state.items,
		comments: s.state.comments,
		vacated:  make([]bool, len(s.lines)),
		claimed:  make([]bool, len(s.lines)),
		written:  map[string]int{},

		keptComment: map[int]bool{},
	}
	return &splicer{src: s.src, lines: s.lines, docEnd: s.docEnd, state: state, noWiden: true}
}

func (s *splicer) indexLines() {
	s.lines = nil
	pos := 0
	for pos < len(s.src) {
		i := strings.IndexByte(s.src[pos:], '\n')
		if i < 0 {
			s.lines = append(s.lines, sourceLine{start: pos, end: len(s.src), next: len(s.src)})
			return
		}
		end := pos + i
		if end > pos && s.src[end-1] == '\r' {
			s.lines = append(s.lines, sourceLine{start: pos, end: end - 1, next: end + 1})
		} else {
			s.lines = append(s.lines, sourceLine{start: pos, end: end, next: end + 1})
		}
		pos = end + 1
	}
}

func (s *splicer) text(i int) string { return s.src[s.lines[i].start:s.lines[i].end] }

func (s *splicer) newline() string {
	for _, line := range s.lines {
		if line.next > line.end && s.src[line.end:line.next] == "\r\n" {
			return "\r\n"
		}
		if line.next > line.end {
			return "\n"
		}
	}
	return "\n"
}

func lineIndent(text string) int { return len(text) - len(strings.TrimLeft(text, " ")) }

func isBlankLine(text string) bool { return strings.TrimSpace(text) == "" }

func isCommentLine(text string) bool { return strings.HasPrefix(strings.TrimLeft(text, " \t"), "#") }

// lineOf returns the index of the source line containing the byte offset.
func (s *splicer) lineOf(offset int) int {
	i := sort.Search(len(s.lines), func(i int) bool { return s.lines[i].start > offset })
	if i == 0 {
		return 0
	}
	return i - 1
}

// offset converts a 1-based line and rune column into a byte offset.
func (s *splicer) offset(line, column int) (int, bool) {
	if line < 1 || line > len(s.lines) || column < 1 {
		return 0, false
	}
	text := s.text(line - 1)
	pos := 0
	for n := 1; n < column; n++ {
		if pos >= len(text) {
			return 0, false
		}
		_, width := utf8.DecodeRuneInString(text[pos:])
		pos += width
	}
	return s.lines[line-1].start + pos, true
}

func needsStructuralFallback(node *yaml.Node) bool {
	return node.Kind == yaml.AliasNode || node.Anchor != ""
}

func hasMergeKey(node *yaml.Node) bool {
	if node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if isConfigMergeKey(node.Content[i]) || node.Content[i].Kind == yaml.AliasNode {
			return true
		}
	}
	return false
}

// diffNode appends the edits that turn pristine into desired. An errSpliceEscalate
// result asks the caller to replace the enclosing entry instead.
func (s *splicer) diffNode(pristine, desired *yaml.Node, root bool) error {
	if nodesEquivalent(pristine, desired) {
		return nil
	}
	if pristine.Kind == yaml.AliasNode && desired.Kind != yaml.AliasNode {
		// A value that borrowed an anchor is replaced in place; the anchor's source is untouched.
		return s.escalate(root, "alias value replaced")
	}
	if needsStructuralFallback(pristine) || needsStructuralFallback(desired) || hasMergeKey(pristine) || hasMergeKey(desired) {
		return errSpliceFallback{"anchor, alias or merge key changed"}
	}
	if pristine.Kind != desired.Kind {
		return s.escalate(root, "kind changed")
	}
	switch pristine.Kind {
	case yaml.ScalarNode:
		return s.setScalar(pristine, desired, root)
	case yaml.MappingNode:
		return s.diffMapping(pristine, desired, root)
	case yaml.SequenceNode:
		return s.diffSequence(pristine, desired, root)
	}
	return s.escalate(root, "unsupported node kind")
}

// splicerMark is the splicer state a child diff can change before it escalates.
type splicerMark struct {
	edits int
	kept  map[int]bool
}

func (s *splicer) mark() splicerMark {
	return splicerMark{edits: len(s.edits), kept: maps.Clone(s.state.keptComment)}
}

// rollback drops what a child diff queued since mark, so the entry that replaces the
// child is the only edit over its lines.
func (s *splicer) rollback(m splicerMark) {
	s.edits = s.edits[:m.edits]
	s.state.keptComment = m.kept
}

func (s *splicer) escalate(root bool, reason string) error {
	if root {
		return errSpliceFallback{reason}
	}
	return errSpliceEscalate{reason}
}

func (s *splicer) setScalar(pristine, desired *yaml.Node, root bool) error {
	if root {
		return errSpliceFallback{"root scalar"}
	}
	if pristine.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 || strings.Contains(pristine.Value, "\n") || strings.Contains(desired.Value, "\n") {
		return s.escalate(false, "multi-line scalar")
	}
	start, ok := s.offset(pristine.Line, pristine.Column)
	if !ok || start >= s.docEnd {
		return s.escalate(false, "scalar position unknown")
	}
	lineEnd := s.lines[pristine.Line-1].end
	token, ok := scalarToken(s.src[start:lineEnd], pristine.Style)
	if !ok {
		return s.escalate(false, "scalar token not found")
	}
	var parsed yaml.Node
	if yaml.Unmarshal([]byte(token), &parsed) != nil || len(parsed.Content) != 1 || parsed.Content[0].Value != pristine.Value || parsed.Content[0].Tag != pristine.Tag {
		return s.escalate(false, "scalar token does not match its value")
	}
	replacement := *desired
	replacement.HeadComment, replacement.LineComment, replacement.FootComment = "", "", ""
	replacement.Line, replacement.Column = 0, 0
	if replacement.Tag == "!!str" && pristine.Tag == "!!str" {
		replacement.Style = pristine.Style
	}
	rendered, err := yaml.Marshal(&replacement)
	if err != nil {
		return s.escalate(false, "scalar render failed")
	}
	text := strings.TrimRight(string(rendered), "\r\n")
	if strings.Contains(text, "\n") || strings.HasPrefix(text, "|") || strings.HasPrefix(text, ">") {
		return s.escalate(false, "scalar renders on several lines")
	}
	s.edits = append(s.edits, spliceEdit{start: start, end: start + len(token), text: text})
	return nil
}

// scalarToken returns the source text of a single-line scalar that starts rest.
func scalarToken(rest string, style yaml.Style) (string, bool) {
	if rest == "" {
		return "", false
	}
	switch {
	case style&yaml.DoubleQuotedStyle != 0:
		for i := 1; i < len(rest); i++ {
			if rest[i] == '\\' {
				i++
			} else if rest[i] == '"' {
				return rest[:i+1], true
			}
		}
		return "", false
	case style&yaml.SingleQuotedStyle != 0:
		for i := 1; i < len(rest); i++ {
			if rest[i] == '\'' {
				if i+1 < len(rest) && rest[i+1] == '\'' {
					i++
					continue
				}
				return rest[:i+1], true
			}
		}
		return "", false
	}
	if strings.ContainsAny(rest[:1], "!&*|>[{") {
		return "", false
	}
	end := len(rest)
	for i := 0; i < len(rest); i++ {
		if rest[i] == '#' && i > 0 && (rest[i-1] == ' ' || rest[i-1] == '\t') {
			end = i
			break
		}
	}
	token := strings.TrimRight(rest[:end], " \t")
	if token == "" {
		return "", false
	}
	return token, true
}

// entryLast returns the last content line of the entry that starts on line first
// and whose key (or dash) sits at column indent. Blank and comment lines inside the
// entry, whatever their indentation, belong to it; the ones after its last content
// line do not. A compact sequence continues at the key's own indentation.
func (s *splicer) entryLast(first, indent int, compactSequence bool) int {
	last := first
	for i := first + 1; i < len(s.lines) && s.lines[i].start < s.docEnd; i++ {
		text := s.text(i)
		if isBlankLine(text) || isCommentLine(text) {
			continue
		}
		ind := lineIndent(text)
		if ind > indent || (compactSequence && ind == indent && strings.HasPrefix(strings.TrimLeft(text, " "), "- ")) {
			last = i
			continue
		}
		break
	}
	return last
}

// headStart walks up over the comment lines directly above an entry (no blank line
// between) at the entry's own indentation; those belong to the entry.
func (s *splicer) headStart(line, indent int) int {
	for line > 0 {
		text := s.text(line - 1)
		if isCommentLine(text) && lineIndent(text) == indent {
			line--
			continue
		}
		break
	}
	return line
}

// normalizeRequestStyles gives nodes that came from a request body (no source
// position) block collections and encoder-chosen quoting; nodes parsed from the
// file keep the style the user wrote.
func normalizeRequestStyles(node *yaml.Node) {
	if node.Line == 0 {
		switch node.Kind {
		case yaml.MappingNode, yaml.SequenceNode:
			node.Style &^= yaml.FlowStyle
		case yaml.ScalarNode:
			if node.Tag == "!!str" {
				node.Style &^= yaml.DoubleQuotedStyle | yaml.SingleQuotedStyle
			}
		}
	}
	for _, child := range node.Content {
		normalizeRequestStyles(child)
	}
}

// unquoteRequestStrings lets the encoder choose the quoting of strings that came
// from a request body (no source position) instead of the JSON parser's double quotes.
func unquoteRequestStrings(node *yaml.Node) {
	if node.Kind == yaml.ScalarNode && node.Line == 0 && node.Tag == "!!str" {
		node.Style &^= yaml.DoubleQuotedStyle | yaml.SingleQuotedStyle
	}
	for _, child := range node.Content {
		unquoteRequestStrings(child)
	}
}

func (s *splicer) diffMapping(pristine, desired *yaml.Node, root bool) error {
	if pristine.Style&yaml.FlowStyle != 0 || len(pristine.Content) == 0 {
		return s.escalate(root, "flow or empty mapping")
	}
	if len(desired.Content) == 0 {
		return s.escalate(root, "mapping emptied")
	}
	matched := make(map[int]bool)
	var added []int
	for i := 0; i+1 < len(desired.Content); i += 2 {
		key := desired.Content[i].Value
		index := findMapKeyIndex(pristine, key)
		if index < 0 {
			added = append(added, i)
			continue
		}
		matched[index] = true
		before := s.mark()
		if err := s.diffNode(pristine.Content[index+1], desired.Content[i+1], false); err != nil {
			if _, escalate := err.(errSpliceEscalate); !escalate {
				return err
			}
			s.rollback(before)
			if err = s.replacePair(pristine, index, desired.Content[i], desired.Content[i+1]); err != nil {
				return s.escalateOr(root, err)
			}
		}
	}
	for i := 0; i+1 < len(pristine.Content); i += 2 {
		if matched[i] {
			continue
		}
		if err := s.deletePair(pristine, i); err != nil {
			return s.escalateOr(root, err)
		}
	}
	if len(added) == 0 {
		return nil
	}
	return s.insertPairs(pristine, desired, added, root)
}

func (s *splicer) escalateOr(root bool, err error) error {
	if _, escalate := err.(errSpliceEscalate); escalate && root {
		return errSpliceFallback{err.Error()}
	}
	return err
}

// pairRange returns the first and last line of a key's entry, head comments included.
func (s *splicer) pairRange(mapping *yaml.Node, index int) (start, end, indent int, err error) {
	key, value := mapping.Content[index], mapping.Content[index+1]
	startOffset, ok := s.offset(key.Line, key.Column)
	if !ok || key.Line < 1 {
		return 0, 0, 0, errSpliceEscalate{"key position unknown"}
	}
	line := key.Line - 1
	if strings.TrimLeft(s.src[s.lines[line].start:startOffset], " ") != "" {
		return 0, 0, 0, errSpliceEscalate{"key does not start its line"}
	}
	indent = key.Column - 1
	compact := value.Kind == yaml.SequenceNode && value.Style&yaml.FlowStyle == 0
	return s.headStart(line, indent), s.entryLast(line, indent, compact), indent, nil
}

// hasComment reports a comment on any of the lines first..last.
func (s *splicer) hasComment(first, last int) bool {
	for i := first; i <= last && i < len(s.lines); i++ {
		if s.state.comments[i] != "" {
			return true
		}
	}
	return false
}

// withoutSource copies a node as new text, without its position and comments in the file.
func withoutSource(node *yaml.Node) *yaml.Node {
	fresh := *node
	fresh.Line, fresh.Column = 0, 0
	fresh.HeadComment, fresh.LineComment, fresh.FootComment = "", "", ""
	return &fresh
}

func (s *splicer) replacePair(mapping *yaml.Node, index int, key, value *yaml.Node) error {
	_, last, indent, err := s.pairRange(mapping, index)
	if err != nil {
		return err
	}
	// Head comments stay in the file; only the key line onward is rewritten.
	keyLine := mapping.Content[index].Line - 1
	// The comments inside an emptied collection go with the entries that owned them.
	if value.Kind != yaml.ScalarNode && len(value.Content) == 0 {
		key = withoutSource(key)
	} else if s.hasComment(keyLine+1, last) {
		return errSpliceEscalate{"a rewritten entry holds comments"}
	}
	keepFlow := mapping.Content[index+1].Style&yaml.FlowStyle != 0
	s.state.keptComment[keyLine] = true
	s.edits = append(s.edits, spliceEdit{start: s.lines[keyLine].start, end: s.lines[last].next, wholeLines: true, render: func() (string, error) {
		text, err := s.renderPair(key, value, indent, keepFlow)
		if err != nil {
			return "", err
		}
		return s.keepLineComment(text, keyLine), nil
	}})
	return nil
}

// keepLineComment puts the trailing comment of a rewritten source line back on the
// first line of its replacement, once: a first line that already carries it, because
// the value node was copied with its comment, is trimmed and written again here.
func (s *splicer) keepLineComment(rendered string, line int) string {
	comment := s.state.comments[line]
	if comment == "" {
		return rendered
	}
	text := s.text(line)
	code := text[:strings.LastIndex(text, comment)]
	gap := code[len(strings.TrimRight(code, " \t")):]
	end := strings.IndexAny(rendered, "\r\n")
	if end < 0 {
		end = len(rendered)
	}
	first := rendered[:end]
	if trailingComment(first) == comment {
		first = strings.TrimRight(first[:strings.LastIndex(first, comment)], " \t")
	} else {
		s.state.written[comment]++
	}
	return first + gap + comment + rendered[end:]
}

func (s *splicer) lineEndWithBreak(line int) int { return s.lines[line].next }

func (s *splicer) renderPair(key, value *yaml.Node, indent int, keepFlow bool) (string, error) {
	pair := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{deepCopyNode(key), deepCopyNode(value)}}
	pair.Content[0].HeadComment = ""
	unquoteRequestStrings(pair)
	if !keepFlow {
		NormalizeCollectionNodeStyles(pair)
	}
	return s.renderFragment(pair, indent)
}

func (s *splicer) deletePair(mapping *yaml.Node, index int) error {
	first, last, _, err := s.pairRange(mapping, index)
	if err != nil {
		return err
	}
	s.queueDeletion(first, last)
	return nil
}

func (s *splicer) queueDeletion(first, last int) {
	s.edits = append(s.edits, spliceEdit{start: s.lines[first].start, end: s.lines[last].next, wholeLines: true, widen: !s.noWiden})
}

func (s *splicer) insertPairs(pristine, desired *yaml.Node, added []int, root bool) error {
	// Keys the desired mapping lists before its first existing key go in front of it,
	// which is where the full re-encode would put them (a migration's config-version).
	leading := 0
	for leading < len(added) && added[leading] == 2*leading {
		leading++
	}
	if leading > 0 && 2*leading < len(desired.Content) {
		if err := s.insertLeadingPairs(pristine, desired, added[:leading]); err != nil {
			return s.escalateOr(root, err)
		}
		added = added[leading:]
		if len(added) == 0 {
			return nil
		}
	}
	lastIndex := len(pristine.Content) - 2
	_, last, indent, err := s.pairRange(pristine, lastIndex)
	if err != nil {
		return s.escalateOr(root, err)
	}
	at := s.lineEndWithBreak(last)
	s.edits = append(s.edits, spliceEdit{start: at, end: at, render: func() (string, error) {
		return s.renderPairs(desired, added, indent)
	}})
	return nil
}

func (s *splicer) renderPairs(desired *yaml.Node, added []int, indent int) (string, error) {
	var text strings.Builder
	for _, i := range added {
		fragment, err := s.renderPair(desired.Content[i], desired.Content[i+1], indent, false)
		if err != nil {
			return "", err
		}
		text.WriteString(fragment)
	}
	return text.String(), nil
}

func (s *splicer) insertLeadingPairs(pristine, desired *yaml.Node, added []int) error {
	head, _, indent, err := s.pairRange(pristine, 0)
	if err != nil {
		return err
	}
	at := s.lines[head].start
	s.edits = append(s.edits, spliceEdit{start: at, end: at, render: func() (string, error) {
		return s.renderPairs(desired, added, indent)
	}})
	return nil
}

type itemPlace struct {
	dashColumn int
	first      int
}

func (s *splicer) itemPlace(element *yaml.Node) (itemPlace, error) {
	start, ok := s.offset(element.Line, element.Column)
	if !ok || element.Line < 1 {
		return itemPlace{}, errSpliceEscalate{"item position unknown"}
	}
	before := s.src[s.lines[element.Line-1].start:start]
	trimmed := strings.TrimRight(before, " ")
	if !strings.HasSuffix(trimmed, "-") || strings.TrimLeft(strings.TrimSuffix(trimmed, "-"), " ") != "" {
		return itemPlace{}, errSpliceEscalate{"sequence item is not on a plain dash line"}
	}
	return itemPlace{dashColumn: len(trimmed) - 1, first: element.Line - 1}, nil
}

// itemLines returns the first and last line of a sequence item, head comments included.
func (s *splicer) itemLines(place itemPlace) (int, int) {
	return s.headStart(place.first, place.dashColumn), s.entryLast(place.first, place.dashColumn, false)
}

func (s *splicer) diffSequence(pristine, desired *yaml.Node, root bool) error {
	if pristine.Style&yaml.FlowStyle != 0 || len(pristine.Content) == 0 {
		return s.escalate(root, "flow or empty sequence")
	}
	if len(desired.Content) == 0 {
		return s.escalate(root, "sequence emptied")
	}
	used := make([]bool, len(pristine.Content))
	pair := make([]int, len(desired.Content))
	for i, element := range desired.Content {
		pair[i] = -1
		if element.Line > 0 {
			for j, old := range pristine.Content {
				if !used[j] && old.Line == element.Line && old.Column == element.Column {
					pair[i], used[j] = j, true
					break
				}
			}
		}
	}
	for i, element := range desired.Content {
		if pair[i] >= 0 {
			continue
		}
		for j, old := range pristine.Content {
			if !used[j] && nodesEquivalent(old, element) {
				pair[i], used[j] = j, true
				break
			}
		}
	}
	for i, element := range desired.Content {
		id := sequenceElementIdentity(element)
		if pair[i] >= 0 || id == "" {
			continue
		}
		for j, old := range pristine.Content {
			if !used[j] && sequenceElementIdentity(old) == id {
				pair[i], used[j] = j, true
				break
			}
		}
	}
	// Request-built items (no source position) that are unmatched on both sides between
	// two matched neighbours, in equal number, are the same entries edited: pair them in
	// order so the entry keeps its own lines and comments.
	zipRequestGaps(pair, used, desired.Content, len(pristine.Content))
	// Items outside the longest in-order run were moved: their source is deleted and the
	// item is written again at its new place from that source's own text. Stamping the
	// source position on the desired item says where that text is, whoever built the item.
	keep := inOrderRun(pair)
	for i, j := range pair {
		if j >= 0 && !keep[i] {
			desired.Content[i].Line, desired.Content[i].Column = pristine.Content[j].Line, pristine.Content[j].Column
			used[j], pair[i] = false, -1
		}
	}
	for i, j := range pair {
		if j < 0 {
			continue
		}
		before := s.mark()
		if err := s.diffNode(pristine.Content[j], desired.Content[i], false); err != nil {
			if _, escalate := err.(errSpliceEscalate); !escalate {
				return err
			}
			s.rollback(before)
			if err = s.replaceItem(pristine.Content[j], desired.Content[i]); err != nil {
				return s.escalateOr(root, err)
			}
		}
	}
	for j, old := range pristine.Content {
		if used[j] {
			continue
		}
		place, err := s.itemPlace(old)
		if err != nil {
			return s.escalateOr(root, err)
		}
		first, last := s.itemLines(place)
		s.queueDeletion(first, last)
	}
	return s.insertItems(pristine, desired, pair, root)
}

// zipRequestGaps pairs, within each stretch between two matched neighbours, the unmatched
// request-built desired items with the unused pristine items when both counts are equal.
// A reordered list is left alone.
func zipRequestGaps(pair []int, used []bool, desired []*yaml.Node, pristineLen int) {
	previousAnchor, desiredStart := -1, 0
	zip := func(desiredEnd, pristineEnd int) {
		var wanted, old []int
		for i := desiredStart; i < desiredEnd; i++ {
			if pair[i] < 0 {
				if desired[i].Line > 0 {
					return
				}
				wanted = append(wanted, i)
			}
		}
		for j := previousAnchor + 1; j < pristineEnd; j++ {
			if !used[j] {
				old = append(old, j)
			}
		}
		if len(wanted) != len(old) {
			return
		}
		for k := range wanted {
			pair[wanted[k]], used[old[k]] = old[k], true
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
		previousAnchor, desiredStart = j, i+1
	}
	zip(len(pair), pristineLen)
}

// inOrderRun marks the desired positions that belong to a longest increasing run of matched indexes.
func inOrderRun(pair []int) []bool {
	n := len(pair)
	length, from := make([]int, n), make([]int, n)
	best := -1
	for i := range pair {
		length[i], from[i] = 0, -1
		if pair[i] < 0 {
			continue
		}
		length[i] = 1
		for k := 0; k < i; k++ {
			if pair[k] >= 0 && pair[k] < pair[i] && length[k]+1 > length[i] {
				length[i], from[i] = length[k]+1, k
			}
		}
		if best < 0 || length[i] > length[best] {
			best = i
		}
	}
	keep := make([]bool, n)
	for i := best; i >= 0; i = from[i] {
		keep[i] = true
	}
	return keep
}

func (s *splicer) replaceItem(old, desired *yaml.Node) error {
	place, err := s.itemPlace(old)
	if err != nil {
		return err
	}
	_, last := s.itemLines(place)
	if s.hasComment(place.first+1, last) {
		return errSpliceEscalate{"a rewritten entry holds comments"}
	}
	s.state.keptComment[place.first] = true
	// Written as new text: with its source position it would count as an item moved onto itself.
	item := withoutSource(desired)
	s.edits = append(s.edits, spliceEdit{start: s.lines[place.first].start, end: s.lines[last].next, wholeLines: true, render: func() (string, error) {
		text, err := s.renderItem(item, place.dashColumn)
		if err != nil {
			return "", err
		}
		return s.keepLineComment(text, place.first), nil
	}})
	return nil
}

func (s *splicer) renderItem(element *yaml.Node, dashColumn int) (string, error) {
	item := deepCopyNode(element)
	item.HeadComment = ""
	unquoteRequestStrings(item)
	sequence := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Content: []*yaml.Node{item}}
	NormalizeCollectionNodeStyles(sequence)
	return s.renderFragment(sequence, dashColumn)
}

func (s *splicer) insertItems(pristine, desired *yaml.Node, pair []int, root bool) error {
	anchorOld := -1
	for i, element := range desired.Content {
		if pair[i] >= 0 {
			anchorOld = pair[i]
			continue
		}
		var at, dashColumn int
		if anchorOld < 0 {
			place, err := s.itemPlace(pristine.Content[0])
			if err != nil {
				return s.escalateOr(root, err)
			}
			dashColumn = place.dashColumn
			first, _ := s.itemLines(place)
			at = s.lines[first].start
		} else {
			place, err := s.itemPlace(pristine.Content[anchorOld])
			if err != nil {
				return s.escalateOr(root, err)
			}
			dashColumn = place.dashColumn
			_, last := s.itemLines(place)
			at = s.lineEndWithBreak(last)
		}
		element := element
		s.edits = append(s.edits, spliceEdit{start: at, end: at, render: func() (string, error) {
			return s.renderItem(element, dashColumn)
		}})
	}
	return nil
}

// ---- rendering fragments --------------------------------------------------------

type pendingMove struct {
	name         string
	source, item *yaml.Node
}

// renderFragment encodes node at the given indentation. Sequence items that move
// from elsewhere in the file are written as their own source text, so their
// comments, blank lines and unknown keys travel with them; every other node
// positioned in the file is written without comments, because its comments
// stay where they are.
func (s *splicer) renderFragment(node *yaml.Node, indent int) (string, error) {
	var moves []pendingMove
	if err := s.prepareFragment(node, &moves, false); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(node); err != nil {
		_ = encoder.Close()
		return "", err
	}
	if err := encoder.Close(); err != nil {
		return "", err
	}
	s.state.addWritten(buf.String())
	nl := s.newline()
	pad := strings.Repeat(" ", indent)
	var out strings.Builder
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			out.WriteString(nl)
			continue
		}
		if move, dash, ok := placeholderOn(line, moves); ok {
			text, err := s.carryItem(move, indent+dash)
			if err != nil {
				return "", err
			}
			out.WriteString(text)
			continue
		}
		out.WriteString(pad)
		out.WriteString(line)
		out.WriteString(nl)
	}
	return out.String(), nil
}

func placeholderOn(line string, moves []pendingMove) (pendingMove, int, bool) {
	trimmed := strings.TrimLeft(line, " ")
	for _, move := range moves {
		if trimmed == "- "+move.name {
			return move, len(line) - len(trimmed), true
		}
	}
	return pendingMove{}, 0, false
}

// prepareFragment strips the comments of nodes read from the file and swaps each item
// that moves in from another place for a placeholder line.
func (s *splicer) prepareFragment(node *yaml.Node, moves *[]pendingMove, flow bool) error {
	if node.Line > 0 {
		node.HeadComment, node.LineComment, node.FootComment = "", "", ""
	}
	flow = flow || node.Style&yaml.FlowStyle != 0
	for i, child := range node.Content {
		if child.Line > 0 {
			if err := s.checkNoLostComments(node, i); err != nil {
				return err
			}
		}
		if node.Kind == yaml.SequenceNode && child.Line > 0 {
			if source := s.state.items[[2]int{child.Line, child.Column}]; source != nil {
				if place, err := s.itemPlace(source); err == nil {
					first, last := s.itemLines(place)
					if !s.vacatedUnclaimed(first, last) && s.losesComments(first, last) {
						return errSpliceFallback{"a moved item overlaps another moved item"}
					}
					if s.vacatedUnclaimed(first, last) {
						if flow {
							return errSpliceFallback{"a moved item cannot be carried here"}
						}
						s.claim(first, last)
						name := fmt.Sprintf("__cpa_move_%d__", len(*moves)+1)
						*moves = append(*moves, pendingMove{name: name, source: source, item: child})
						node.Content[i] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}
						continue
					}
				}
			}
		}
		if err := s.prepareFragment(child, moves, flow); err != nil {
			return err
		}
	}
	return nil
}

// checkNoLostComments refuses to write a mapping pair read from the file when the
// lines it occupied are being removed together with comments the copy would not carry.
func (s *splicer) checkNoLostComments(parent *yaml.Node, index int) error {
	if parent.Kind != yaml.MappingNode || index%2 != 0 || index+1 >= len(parent.Content) {
		return nil
	}
	key, value := parent.Content[index], parent.Content[index+1]
	line := key.Line - 1
	if line < 0 || line >= len(s.lines) || !s.state.isVacated(line) {
		return nil
	}
	indent := key.Column - 1
	compact := value.Kind == yaml.SequenceNode && value.Style&yaml.FlowStyle == 0
	first, last := s.headStart(line, indent), s.entryLast(line, indent, compact)
	for i := first; i <= last; i++ {
		if s.state.isVacated(i) && s.state.comments[i] != "" && !s.state.keptComment[i] {
			return errSpliceFallback{"a moved entry holds comments"}
		}
	}
	return nil
}

// losesComments reports comment lines among first..last that an edit removes and that
// nothing written keeps.
func (s *splicer) losesComments(first, last int) bool {
	for i := first; i <= last; i++ {
		if s.state.isVacated(i) && s.state.comments[i] != "" && !s.state.keptComment[i] {
			return true
		}
	}
	return false
}

func (s *splicer) vacatedUnclaimed(first, last int) bool {
	for i := first; i <= last; i++ {
		if !s.state.isVacated(i) || s.state.isClaimed(i) {
			return false
		}
	}
	return true
}

func (s *splicer) claim(first, last int) {
	for i := first; i <= last; i++ {
		s.state.setClaimed(i)
	}
}

// carryItem returns the source text of a moved item, with the changes the new
// tree makes to it applied, indented to the dash column at its new place.
func (s *splicer) carryItem(move pendingMove, dash int) (string, error) {
	place, err := s.itemPlace(move.source)
	if err != nil {
		return "", errSpliceFallback{err.Error()}
	}
	first, last := s.itemLines(place)
	lo, hi := s.lines[first].start, s.lines[last].next
	sub := s.child(first, last+1)
	if err = sub.diffNode(move.source, move.item, false); err != nil {
		return "", errSpliceFallback{"a moved item cannot be edited in place: " + err.Error()}
	}
	text, err := sub.applyWithin(lo, hi)
	if err != nil {
		return "", errSpliceFallback{err.Error()}
	}
	text, ok := reindentBlock(text, dash-place.dashColumn)
	if !ok {
		return "", errSpliceFallback{"a moved item cannot be re-indented"}
	}
	s.state.addWritten(text)
	return text, nil
}

// reindentBlock shifts every line of text by delta columns. A comment or blank line
// may lose less than delta when it has fewer leading spaces; a content line may not.
func reindentBlock(text string, delta int) (string, bool) {
	if delta == 0 {
		return text, true
	}
	var out strings.Builder
	for _, line := range strings.SplitAfter(text, "\n") {
		if line == "" {
			continue
		}
		body := strings.TrimRight(line, "\r\n")
		ending := line[len(body):]
		switch {
		case strings.TrimSpace(body) == "":
			out.WriteString(body)
		case delta > 0:
			out.WriteString(strings.Repeat(" ", delta) + body)
		default:
			lead := lineIndent(body)
			if lead < -delta {
				if !isCommentLine(body) {
					return "", false
				}
				out.WriteString(body[lead:])
			} else {
				out.WriteString(body[-delta:])
			}
		}
		out.WriteString(ending)
	}
	return out.String(), true
}

// ---- edit resolution --------------------------------------------------------------

// apply resolves every queued edit against the source text and returns the result.
func (s *splicer) apply() (string, error) {
	s.markVacated()
	if err := s.evaluate(); err != nil {
		return "", err
	}
	if err := s.checkKeptAndCarried(); err != nil {
		return "", err
	}
	resolved, err := s.resolveEdits(0, s.docEnd)
	if err != nil {
		return "", err
	}
	return applyEdits(s.src, 0, resolved), nil
}

// applyWithin does the same for the copy of an entry spanning [lo, hi) of the source.
func (s *splicer) applyWithin(lo, hi int) (string, error) {
	s.markVacated()
	if err := s.evaluate(); err != nil {
		return "", err
	}
	if err := s.checkKeptAndCarried(); err != nil {
		return "", err
	}
	resolved, err := s.resolveEdits(lo, hi)
	if err != nil {
		return "", err
	}
	return applyEdits(s.src[lo:hi], lo, resolved), nil
}

// checkKeptAndCarried refuses a save that would write one source comment twice: the
// trailing comment of a rewritten line is kept by the rewrite, and the same line was
// also copied to another place.
func (s *splicer) checkKeptAndCarried() error {
	for line := range s.state.keptComment {
		if s.state.isClaimed(line) {
			return fmt.Errorf("a rewritten entry was also moved")
		}
	}
	return nil
}

func (s *splicer) markVacated() {
	for _, edit := range s.edits {
		if !edit.wholeLines {
			continue
		}
		for i := s.lineOf(edit.start); i < len(s.lines) && s.lines[i].start < edit.end; i++ {
			s.state.vacated[i] = true
		}
	}
}

// evaluate renders the edits that wait for the others, in document order.
func (s *splicer) evaluate() error {
	order := make([]int, len(s.edits))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return s.edits[order[a]].start < s.edits[order[b]].start })
	for _, index := range order {
		edit := &s.edits[index]
		if edit.render == nil {
			continue
		}
		text, err := edit.render()
		if err != nil {
			return err
		}
		edit.text, edit.render = text, nil
	}
	return nil
}

// resolveEdits widens deletions over the blank lines around them where nothing else
// is edited, merges overlapping deletions and refuses any other overlap, which
// would corrupt the text.
func (s *splicer) resolveEdits(lo, hi int) ([]spliceEdit, error) {
	edits := append([]spliceEdit(nil), s.edits...)
	for _, edit := range edits {
		if edit.start < lo || edit.end > hi || edit.end < edit.start {
			return nil, fmt.Errorf("an edit lies outside the text it belongs to")
		}
	}
	for i := range edits {
		if edits[i].widen {
			edits[i].start, edits[i].end = s.widenDeletion(i, edits)
		}
	}
	sort.SliceStable(edits, func(a, b int) bool {
		if edits[a].start != edits[b].start {
			return edits[a].start < edits[b].start
		}
		return edits[a].end > edits[a].start && edits[b].end == edits[b].start
	})
	merged := edits[:0]
	for _, edit := range edits {
		if n := len(merged); n > 0 && isPureDeletion(edit) && isPureDeletion(merged[n-1]) && edit.start < merged[n-1].end {
			if edit.end > merged[n-1].end {
				merged[n-1].end = edit.end
			}
			continue
		}
		merged = append(merged, edit)
	}
	for i, edit := range merged {
		for _, other := range merged[:i] {
			switch {
			case other.end > other.start && edit.end > edit.start:
				if edit.start < other.end && other.start < edit.end {
					return nil, fmt.Errorf("two edits overlap")
				}
			case other.end > other.start:
				if other.start < edit.start && edit.start < other.end {
					return nil, fmt.Errorf("an insertion falls inside a removed range")
				}
			case edit.end > edit.start:
				if edit.start < other.start && other.start < edit.end {
					return nil, fmt.Errorf("an insertion falls inside a removed range")
				}
			}
		}
	}
	return merged, nil
}

func isPureDeletion(edit spliceEdit) bool {
	return edit.end > edit.start && edit.text == "" && edit.render == nil
}

// widenDeletion extends deletion index over the blank lines that would otherwise be
// left doubled, as far as no other edit touches them.
func (s *splicer) widenDeletion(index int, edits []spliceEdit) (int, int) {
	first, last := s.lineOf(edits[index].start), s.lineOf(edits[index].end-1)
	free := func(lo, hi int, point func(p int) bool) bool {
		for j, other := range edits {
			if j == index {
				continue
			}
			if other.end > other.start {
				if other.start < hi && lo < other.end {
					return false
				}
			} else if point(other.start) {
				return false
			}
		}
		return true
	}
	end := last
	if first > 0 && isBlankLine(s.text(first-1)) {
		for end+1 < len(s.lines) && s.lines[end+1].start < s.docEnd && isBlankLine(s.text(end+1)) &&
			free(s.lines[end].next, s.lines[end+1].next, func(p int) bool { return p >= s.lines[end].next && p < s.lines[end+1].next }) {
			end++
		}
	}
	trailing := true
	for i := end + 1; i < len(s.lines) && s.lines[i].start < s.docEnd; i++ {
		if !isBlankLine(s.text(i)) {
			trailing = false
			break
		}
	}
	if trailing {
		for first > 0 && isBlankLine(s.text(first-1)) &&
			free(s.lines[first-1].start, s.lines[first].start, func(p int) bool { return p > s.lines[first-1].start && p <= s.lines[first].start }) {
			first--
		}
	}
	return s.lines[first].start, s.lines[end].next
}

// applyEdits applies resolved edits, last offset first, to text that begins at base of the source.
func applyEdits(text string, base int, edits []spliceEdit) string {
	order := make([]int, len(edits))
	for i := range order {
		order[i] = i
	}
	// Later edits first; equal offsets apply last-queued first so queued order is the final text order.
	sort.SliceStable(order, func(i, j int) bool {
		a, b := edits[order[i]], edits[order[j]]
		if a.start != b.start {
			return a.start > b.start
		}
		// At one offset a deletion must run before an insertion, or it would erase the inserted text.
		if (a.end > a.start) != (b.end > b.start) {
			return a.end > a.start
		}
		return order[i] > order[j]
	})
	out := text
	for _, index := range order {
		edit := edits[index]
		out = out[:edit.start-base] + edit.text + out[edit.end-base:]
	}
	return out
}

// ---- comment bookkeeping -----------------------------------------------------------

func (st *spliceState) addWritten(text string) {
	for comment, count := range commentCounts(text) {
		st.written[comment] += count
	}
}

// verifyComments proves that the output holds every comment line of the source that
// was not removed with its owner, once, plus the comments the save itself wrote.
func (s *splicer) verifyComments(out string) error {
	expected := map[string]int{}
	for i, comment := range s.state.comments {
		if comment != "" && !s.state.vacated[i] {
			expected[comment]++
		}
	}
	for comment, count := range s.state.written {
		expected[comment] += count
	}
	got := commentCounts(out)
	for comment, count := range expected {
		if got[comment] != count {
			return errSpliceFallback{fmt.Sprintf("comment %q would be written %d times, not %d", comment, got[comment], count)}
		}
	}
	for comment, count := range got {
		if expected[comment] != count {
			return errSpliceFallback{fmt.Sprintf("comment %q would be written %d times, not %d", comment, count, expected[comment])}
		}
	}
	return nil
}

// commentCounts counts every comment in text, the comment-only lines and the trailing ones.
func commentCounts(text string) map[string]int {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	counts := map[string]int{}
	for _, comment := range commentIndex(lines) {
		if comment != "" {
			counts[comment]++
		}
	}
	return counts
}

// isBlockScalarHeader reports a value token that opens a block scalar: | or >, then indicators.
func isBlockScalarHeader(token string) bool {
	if token == "" || (token[0] != '|' && token[0] != '>') {
		return false
	}
	return strings.Trim(token[1:], "0123456789+-") == ""
}

// commentIndex returns the comment on every line ("" when there is none). The lines
// of a block scalar are text, whatever they start with.
func commentIndex(lines []string) []string {
	out := make([]string, len(lines))
	blockIndent := -1
	for i, line := range lines {
		if blockIndent >= 0 {
			if strings.TrimSpace(line) == "" || contentIndent(line) > blockIndent {
				continue
			}
			blockIndent = -1
		}
		out[i] = trailingComment(line)
		code := line
		if out[i] != "" {
			code = line[:strings.LastIndex(line, out[i])]
		}
		code = strings.TrimRight(code, " \t")
		if fields := strings.Fields(code); len(fields) > 0 && isBlockScalarHeader(fields[len(fields)-1]) {
			blockIndent = contentIndent(line)
		}
	}
	return out
}

// contentIndent is the column where a line's own content starts, looking past list dashes.
func contentIndent(line string) int {
	i := lineIndent(line)
	for strings.HasPrefix(line[i:], "- ") {
		i += 2
		for i < len(line) && line[i] == ' ' {
			i++
		}
	}
	return i
}

// trailingComment returns the comment of a line, from its '#', or "".
func trailingComment(line string) string {
	var previous byte = ' '
	inSingle, inDouble := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inDouble:
			if c == '\\' {
				i++
			} else if c == '"' {
				inDouble = false
			}
		case inSingle:
			if c == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
		case c == '"' && strings.IndexByte(" :-,[{", previous) >= 0:
			inDouble = true
		case c == '\'' && strings.IndexByte(" :-,[{", previous) >= 0:
			inSingle = true
		case c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t'):
			return strings.TrimSpace(line[i:])
		}
		if c != ' ' && c != '\t' {
			previous = c
		} else {
			previous = ' '
		}
	}
	return ""
}
