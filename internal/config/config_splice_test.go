package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func spliceEdit1(t *testing.T, base string, mutate func(root *yaml.Node)) string {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(base), &doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc.Content[0])
	before := spliceFallbackCount.Load()
	out, err := renderConfigDocument([]byte(base), &doc)
	if err != nil {
		t.Fatal(err)
	}
	if spliceFallbackCount.Load() != before {
		t.Fatalf("splice fell back to re-encoding for:\n%s", base)
	}
	return string(out)
}

func setScalarAt(root *yaml.Node, path string, value string) {
	node := yamlPath(root, path)
	node.Value = value
}

func TestSpliceScalarChangeTouchesOneLineOnly(t *testing.T) {
	base := "# head\r\nport: 8317   # spaced\r\n\r\ndebug: false\r\nname: \"quoted\"\r\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		setScalarAt(root, "debug", "true")
		setScalarAt(root, "name", "other")
	})
	want := "# head\r\nport: 8317   # spaced\r\n\r\ndebug: true\r\nname: \"other\"\r\n"
	if out != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestSpliceNoChangeIsByteIdentical(t *testing.T) {
	base := "\ufeff# top\nb: 1   # c\n\n\nc: {a: 1}\n---\nsecond: doc\n"
	if out := spliceEdit1(t, base, func(*yaml.Node) {}); out != base {
		t.Fatalf("got %q", out)
	}
}

func TestSpliceInsertAndDeleteKeepNeighbours(t *testing.T) {
	base := "a: 1\n\n# about b\nb:\n  x: 1   # keep\n  y: 2\n\n# tail\nc: 3\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		b := yamlPath(root, "b")
		b.Content = append(b.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "z"}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "9"})
		deleteYAMLPath(root, "b.y")
	})
	want := "a: 1\n\n# about b\nb:\n  x: 1   # keep\n  z: 9\n\n# tail\nc: 3\n"
	if out != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestSpliceDeleteRemovesAttachedHeadComment(t *testing.T) {
	base := "a: 1\n\n# about b\nb: 2\nc: 3\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) { deleteYAMLPath(root, "b") })
	if out != "a: 1\n\nc: 3\n" {
		t.Fatalf("got %q", out)
	}
}

func TestSpliceSequenceItems(t *testing.T) {
	base := "list:\n  - name: a   # first\n    v: 1\n\n  - name: b\n    v: 2\nafter: 1\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		list := yamlPath(root, "list")
		var item yaml.Node
		_ = yaml.Unmarshal([]byte("name: c\nv: 3\n"), &item)
		ClearConfigNodePositions(&item)
		list.Content = append(list.Content, item.Content[0])
		list.Content = append(list.Content[:0], list.Content[1:]...)
	})
	want := "list:\n  - name: b\n    v: 2\n  - name: c\n    v: 3\nafter: 1\n"
	if !strings.Contains(out, "name: c") || strings.Contains(out, "name: a") || !strings.HasSuffix(out, "after: 1\n") {
		t.Fatalf("got %q want like %q", out, want)
	}
}

func TestSpliceFlowParentIsReplacedWithoutTouchingTheRest(t *testing.T) {
	base := "keep: 1   # c\nflow: {a: 1}\ntail: 2\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		flow := yamlPath(root, "flow")
		flow.Content = append(flow.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "b"}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "2"})
	})
	if !strings.HasPrefix(out, "keep: 1   # c\n") || !strings.HasSuffix(out, "tail: 2\n") || !strings.Contains(out, "b: 2") {
		t.Fatalf("got %q", out)
	}
}

func TestSpliceAnchorChangeFallsBackToEncoding(t *testing.T) {
	base := "base: &b {x: 1}\nuse: *b\n"
	var doc yaml.Node
	_ = yaml.Unmarshal([]byte(base), &doc)
	yamlPath(doc.Content[0], "base.x").Value = "2"
	before := spliceFallbackCount.Load()
	if _, err := renderConfigDocument([]byte(base), &doc); err != nil {
		t.Fatal(err)
	}
	if spliceFallbackCount.Load() != before+1 {
		t.Fatal("anchor edit should use the re-encoding fallback")
	}
}

func TestSpliceUTF16AndLaterDocumentsSurvive(t *testing.T) {
	base := "a: 1\n---\nsecond: doc\n"
	utf16, err := configUTF16Encoding([]byte{0xff, 0xfe}).NewEncoder().Bytes([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	var doc yaml.Node
	if err = yaml.Unmarshal([]byte(base), &doc); err != nil {
		t.Fatal(err)
	}
	// Positions of a UTF-8 parse are valid for the decoded UTF-16 view.
	doc.Content[0].Content[1].Value = "2"
	out, err := renderConfigDocument(utf16, &doc)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := configUTF16Encoding(out).NewDecoder().Bytes(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != "a: 2\n---\nsecond: doc\n" {
		t.Fatalf("got %q", decoded)
	}
}

func TestSpliceReorderedListDoesNotDuplicateTrailingComment(t *testing.T) {
	base := "list:\n  - name: A\n  - name: B\n  # - name: C\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		list := yamlPath(root, "list")
		list.Content[0], list.Content[1] = list.Content[1], list.Content[0]
	})
	if strings.Count(out, "# - name: C") != 1 {
		t.Fatalf("trailing comment duplicated or lost:\n%s", out)
	}
}

func TestSpliceDeletedListItemTakesItsHeadComment(t *testing.T) {
	base := "list:\n  # personal\n  - name: A\n  # work\n  - name: B\nafter: 1\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		list := yamlPath(root, "list")
		list.Content = list.Content[1:]
	})
	if strings.Contains(out, "personal") || !strings.Contains(out, "# work") || !strings.Contains(out, "name: B") {
		t.Fatalf("got:\n%s", out)
	}
}

func TestSpliceCompactListWithCommentAtKeyIndentStaysSpliced(t *testing.T) {
	base := "keep: 1\n\nlist:\n- name: A\n# second\n- name: B\n\ntail: 2\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		list := yamlPath(root, "list")
		list.Content = list.Content[:1]
	})
	if !strings.Contains(out, "keep: 1\n\nlist:") || !strings.Contains(out, "\n\ntail: 2\n") || strings.Contains(out, "name: B") {
		t.Fatalf("got:\n%s", out)
	}
}

func TestSpliceFlowCollectionKeepsLineComment(t *testing.T) {
	base := "models: [m1, m2] # keep\nother: 1\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		models := yamlPath(root, "models")
		models.Content = append(models.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "m3"})
	})
	if !strings.Contains(out, "# keep") || !strings.Contains(out, "m3") {
		t.Fatalf("got:\n%s", out)
	}
}

func TestSpliceMatchesRequestItemsByIdentityAndKeepsCommentsAndPlainStrings(t *testing.T) {
	base := "groups:\n  # first group\n  - name: g1\n    keys:\n      - api-key: a # a key\n  # second group\n  - name: g2\n    keys:\n      - api-key: b\n"
	var request yaml.Node
	if err := yaml.Unmarshal([]byte(`{"groups":[{"name":"g1","keys":[{"api-key":"a2"}]},{"name":"g2","keys":[{"api-key":"b"}]}]}`), &request); err != nil {
		t.Fatal(err)
	}
	ClearConfigNodePositions(&request)
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(base), &doc); err != nil {
		t.Fatal(err)
	}
	doc.Content[0].Content[1] = request.Content[0].Content[1]
	before := spliceFallbackCount.Load()
	out, err := renderConfigDocument([]byte(base), &doc)
	if err != nil {
		t.Fatal(err)
	}
	if spliceFallbackCount.Load() != before {
		t.Fatal("request edit fell back to re-encoding")
	}
	got := string(out)
	for _, want := range []string{"# first group", "# second group", "name: g1", "api-key: a2"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"g1"`) || strings.Contains(got, `"a2"`) == false && strings.Contains(got, "'a2'") {
		t.Fatalf("request strings were quoted:\n%s", got)
	}
}

func TestSpliceDeletingLastEntryLeavesNoTrailingBlankLine(t *testing.T) {
	out := spliceEdit1(t, "a: 1\n\nb: 2\n", func(root *yaml.Node) { deleteYAMLPath(root, "b") })
	if out != "a: 1\n" {
		t.Fatalf("got %q", out)
	}
}

func prependScalarPair(root *yaml.Node, key, value string) {
	root.Content = append([]*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		{Kind: yaml.ScalarNode, Tag: "!!int", Value: value},
	}, root.Content...)
}

func TestSpliceInsertsLeadingKeysBeforeTheFirstKey(t *testing.T) {
	for name, tc := range map[string]struct{ base, want string }{
		"blank line after the header": {
			"# CPA config\n\nport: 8317\ndebug: false\n",
			"# CPA config\n\nconfig-version: 8\nport: 8317\ndebug: false\n",
		},
		"comment attached to the first key": {
			"# about port\nport: 8317\n",
			"config-version: 8\n# about port\nport: 8317\n",
		},
		"no comments": {
			"port: 8317\n",
			"config-version: 8\nport: 8317\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := spliceEdit1(t, tc.base, func(root *yaml.Node) { prependScalarPair(root, "config-version", "8") })
			if out != tc.want {
				t.Fatalf("got:\n%q\nwant:\n%q", out, tc.want)
			}
		})
	}
}

func TestSpliceInsertsLeadingKeysInANestedMapping(t *testing.T) {
	base := "server:\n  port: 8317\n  host: x\nother: 1\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) { prependScalarPair(yamlPath(root, "server"), "first", "1") })
	if want := "server:\n  first: 1\n  port: 8317\n  host: x\nother: 1\n"; out != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
}

func TestMigratingSaveWritesTheVersionMarkerBeforeTheFirstKeyWithoutReencoding(t *testing.T) {
	raw := "# CPA config\n\nport: 8317 # keep\nmy-unknown: 1\n"
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Debug = true
	before := spliceFallbackCount.Load()
	if err = SaveConfigPreserveComments(file, cfg, true); err != nil {
		t.Fatal(err)
	}
	out, _ := os.ReadFile(file)
	text := string(out)
	if !strings.HasPrefix(text, "# CPA config\n\nconfig-version: 8\n") {
		t.Fatalf("version marker is not the first key:\n%s", text)
	}
	if !strings.Contains(text, "# keep") || !strings.Contains(text, "my-unknown: 1") {
		t.Fatalf("migration lost data:\n%s", text)
	}
	if spliceFallbackCount.Load() != before {
		t.Fatalf("migration fell back to re-encoding:\n%s", text)
	}
	loaded, err := ParseConfigBytes(out)
	if err != nil || !loaded.Debug {
		t.Fatalf("migrated file does not load as saved: %v", err)
	}
}

func TestSpliceDeletingAScalarKeyLeavesACommentIndentedDeeperThanIt(t *testing.T) {
	base := "outer:\n  x: 1\n    # odd\n  y: 2\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) {
		outer := yamlPath(root, "outer")
		outer.Content = outer.Content[2:]
	})
	if want := "outer:\n    # odd\n  y: 2\n"; out != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestSpliceDeletingAMappingKeyLeavesAFootCommentBelowItsLastLine(t *testing.T) {
	base := "a:\n  b: 1\n  # foot of a\nc: 2\n"
	out := spliceEdit1(t, base, func(root *yaml.Node) { root.Content = root.Content[2:] })
	if want := "  # foot of a\nc: 2\n"; out != want {
		t.Fatalf("got %q want %q", out, want)
	}
}

func TestSpliceDeletingBlankLineSeparatedItemsNeverOverlapsTheirNeighbours(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		base := strings.ReplaceAll("server:\n  server-id: 5b0f1c7e-2d4a-4e6b-9c3a-7a1f0e8d2b4c\ngemini-api-key:\n  - api-key: x\n\n  - api-key: a\n\n  - api-key: b\n", "\n", newline)
		file := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(file, []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(file)
		if err != nil {
			t.Fatal(err)
		}
		cfg.GeminiKey = cfg.GeminiKey[:1]
		if err = SaveConfigPreserveComments(file, cfg); err != nil {
			t.Fatalf("save panicked or failed: %v", err)
		}
		data, _ := os.ReadFile(file)
		if loaded, err := ParseConfigBytes(data); err != nil || len(loaded.GeminiKey) != 1 {
			t.Fatalf("result does not load as one key: %v\n%s", err, data)
		}
	}
}

func TestSpliceKeepsACommentedOutFieldInsideANestedBlockWithoutReencoding(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		base := strings.ReplaceAll("items:\n  - api-key: a\n#    prefix: old\n    base-url: https://a.example\n\n  - api-key: b\n\nlast: 1\n", "\n", newline)
		var doc yaml.Node
		docs, err := decodeConfigStream([]byte(base))
		if err != nil || len(docs) != 1 {
			t.Fatal(err)
		}
		doc = *docs[0]
		items := yamlPath(doc.Content[0], "items")
		items.Content = items.Content[1:]
		before := spliceFallbackCount.Load()
		out, err := renderConfigDocument([]byte(base), &doc)
		if err != nil {
			t.Fatal(err)
		}
		if spliceFallbackCount.Load() != before {
			t.Fatalf("a column-0 comment inside an item forced a re-encode (%q):\n%s", newline, out)
		}
		want := strings.ReplaceAll("items:\n\n  - api-key: b\n\nlast: 1\n", "\n", newline)
		if string(out) != want {
			t.Fatalf("got %q want %q", out, want)
		}
	}
}

func TestReencodeKeepsTheLineEndingsOfACRLFFile(t *testing.T) {
	base := "&anchor a: 1\r\nb: *anchor\r\n"
	docs, err := decodeConfigStream([]byte(base))
	if err != nil {
		t.Skipf("fixture is not valid for this parser: %v", err)
	}
	root := docs[0].Content[0]
	root.Content[1].Value = "2"
	out, err := renderConfigDocument([]byte(base), docs[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ReplaceAll(string(out), "\r\n", ""), "\n") {
		t.Fatalf("the re-encode wrote a bare LF: %q", out)
	}
}

func TestMigrationOfACRLFFileWithABOMKeepsBothAndWritesNoBareLF(t *testing.T) {
	raw := "\ufeff# banner\r\nport: 8317\r\n\r\ndebug: true\r\nmy-unknown: 1\r\n"
	migrated, _, err := NormalizeConfigLayout([]byte(raw), true)
	if err != nil {
		t.Fatal(err)
	}
	out := string(migrated)
	if !strings.HasPrefix(out, "\ufeff") || strings.Contains(strings.ReplaceAll(out, "\r\n", ""), "\n") {
		t.Fatalf("BOM or CRLF lost: %q", out)
	}
	if !strings.Contains(out, "my-unknown: 1") || !strings.Contains(out, "# banner") {
		t.Fatalf("migration lost data: %q", out)
	}
}

func TestSpliceMovedItemWhoseChildMovesOutKeepsEveryComment(t *testing.T) {
	base := "items:\n- name: a # ca\n  # in a\n  sub:\n  - s1\n  # about s2\n  - s2 # s2\n- name: b\n"
	docs, err := decodeConfigStream([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	items := yamlPath(docs[0].Content[0], "items")
	a, b := items.Content[0], items.Content[1]
	sub := yamlPath(a, "sub")
	s2 := sub.Content[1]
	sub.Content = sub.Content[:1]
	items.Content = []*yaml.Node{b, a, s2}
	out, err := renderConfigDocument([]byte(base), docs[0])
	if err != nil {
		t.Fatal(err)
	}
	requireSameComments(t, base, string(out))
}

func TestSpliceRequestBuiltEditOfAnIdentifyingFieldKeepsTheEntrysComments(t *testing.T) {
	base := "api-keys:\n  claude:\n  - name: a\n    keys:\n    - api-key: k1 # k1\n      # inner\n      weight: 2\n    - api-key: k2\n"
	docs, err := decodeConfigStream([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	var request yaml.Node
	if err = yaml.Unmarshal([]byte(`{"api-keys":{"claude":[{"name":"a","keys":[{"api-key":"renamed","weight":2},{"api-key":"k2"}]}]}}`), &request); err != nil {
		t.Fatal(err)
	}
	ClearConfigNodePositions(&request)
	before := spliceFallbackCount.Load()
	out, err := renderConfigDocument([]byte(base), &request)
	if err != nil {
		t.Fatal(err)
	}
	_ = docs
	if spliceFallbackCount.Load() != before {
		t.Fatalf("fell back to re-encoding:\n%s", out)
	}
	requireSameComments(t, base, string(out))
}

func TestReencodeKeepsAnEmptyNullAsNull(t *testing.T) {
	raw := "port: 8317\ndebug: false\nx-extra: {a: , b: 1}\n"
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Debug = true
	if err = SaveConfigPreserveComments(file, cfg, true); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(file)
	if strings.Contains(string(data), "''") || !strings.Contains(string(data), "x-extra") {
		t.Fatalf("the empty null became a string or the key was lost:\n%s", data)
	}
}

func TestSaveWritesAZeroCredentialInFlightMaxDetails(t *testing.T) {
	out := saveAfterChange(t, "port: 8317\n", func(cfg *Config) { cfg.CredentialInFlight.MaxDetails = 0 })
	loaded, err := ParseConfigBytes([]byte(out))
	if err != nil || loaded.CredentialInFlight.MaxDetails != 0 {
		t.Fatalf("zero max-details was not saved: %v %d\n%s", err, loaded.CredentialInFlight.MaxDetails, out)
	}
}
