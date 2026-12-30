package config

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

var spliceRandomFixtures = []string{
	"# banner\n\nport: 8317 # inline\n\n# about debug\ndebug: false\nitems:\n  # head a\n  - name: a # ia\n    note: x\n\n  - name: b\n    # odd\n    extra: y\n# - name: older\nother: {a: 1, b: 2}\ntail:\n  - one\n  - two # two\n",
	"servers:\n  - name: s1\n    # note\n    models:\n      - m1\n      # note\n  - name: s2\n    models:\n      - m2\n      # note\n  - name: s3\n# commented field\n    prefix: p\nscript: |\n  # not a comment\n  echo hi\nafter: 1\n",
	"list:\n- a\n# between\n- b\n- c # inline c\nmap:\n  k1: v1\n\n\n  k2: v2\n  # foot\nlast: 1\n",
	"groups:\n  # first\n  - name: g1\n    keys:\n      - api-key: a # ka\n        x-note: 1\n      - api-key: b\n  # second\n  - name: g2\n    keys:\n      - api-key: c\n  - name: g3\n    keys: []\n",
	"flow: [a, b, c] # flow comment\nmap: {x: 1, y: [2, 3]}\nurl: https://example.com/#/path # real comment\nquoted: \"a # not a comment\" # but this is\nlist:\n  - {n: 1, m: 2} # item\n  - {n: 3, m: 4}\n",
	"a:\n  b:\n    c:\n      - name: deep1 # d1\n        # inner\n        v: 1\n      - name: deep2\n        v: 2\n    # after c\n  d: 4\n# trailing banner\ne:\n  - x\n  # between\n  - y\n",
	"first: 1\n---\nsecond:\n  - p # p\n  - q\n# last comment\n",
	"text: \"line one\n  line two\" # quoted multi-line\nitems:\n  - id: 1\n    # c1\n    tags: [t1, t2]\n  - id: 2\n    # c2\n    tags: []\n  - id: 3\n\n\n    # c3\n    tags: [t3]\n",
}

type randomScript struct {
	steps   []string
	deletes bool
}

func collectNodes(node *yaml.Node, maps, seqs *[]*yaml.Node) {
	switch node.Kind {
	case yaml.MappingNode:
		*maps = append(*maps, node)
	case yaml.SequenceNode:
		*seqs = append(*seqs, node)
	}
	for _, child := range node.Content {
		collectNodes(child, maps, seqs)
	}
}

func containsNode(root, target *yaml.Node) bool {
	if root == target {
		return true
	}
	for _, child := range root.Content {
		if containsNode(child, target) {
			return true
		}
	}
	return false
}

func applyRandomEdit(rng *rand.Rand, root *yaml.Node, script *randomScript) {
	var maps, seqs []*yaml.Node
	collectNodes(root, &maps, &seqs)
	switch op := rng.Intn(9); op {
	case 0:
		m := maps[rng.Intn(len(maps))]
		if len(m.Content) >= 2 {
			i := 1 + 2*rng.Intn(len(m.Content)/2)
			if m.Content[i].Kind == yaml.ScalarNode {
				m.Content[i].Value = fmt.Sprintf("v%d", rng.Intn(100))
				m.Content[i].Tag, m.Content[i].Style = "!!str", 0
				script.steps = append(script.steps, "scalar")
			}
		}
	case 1:
		m := maps[rng.Intn(len(maps))]
		m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprintf("new%d_%d", rng.Intn(1000), len(script.steps))}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "1"})
		script.steps = append(script.steps, "add pair")
	case 2:
		m := maps[rng.Intn(len(maps))]
		if len(m.Content) >= 4 {
			i := 2 * rng.Intn(len(m.Content)/2)
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			script.steps, script.deletes = append(script.steps, "delete pair"), true
		}
	case 3:
		if len(seqs) > 0 {
			q := seqs[rng.Intn(len(seqs))]
			if len(q.Content) >= 2 {
				i := rng.Intn(len(q.Content))
				q.Content = append(q.Content[:i], q.Content[i+1:]...)
				script.steps, script.deletes = append(script.steps, "delete item"), true
			}
		}
	case 4:
		if len(seqs) > 0 {
			q := seqs[rng.Intn(len(seqs))]
			rng.Shuffle(len(q.Content), func(i, j int) { q.Content[i], q.Content[j] = q.Content[j], q.Content[i] })
			script.steps = append(script.steps, "shuffle")
		}
	case 5:
		if len(seqs) > 0 {
			q := seqs[rng.Intn(len(seqs))]
			item := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprintf("item%d", rng.Intn(1000))}
			at := rng.Intn(len(q.Content) + 1)
			q.Content = append(q.Content[:at], append([]*yaml.Node{item}, q.Content[at:]...)...)
			script.steps = append(script.steps, "insert item")
		}
	case 6:
		if len(seqs) >= 2 {
			from, to := seqs[rng.Intn(len(seqs))], seqs[rng.Intn(len(seqs))]
			if from != to && len(from.Content) >= 2 {
				i := rng.Intn(len(from.Content))
				item := from.Content[i]
				if containsNode(item, to) {
					return
				}
				from.Content = append(from.Content[:i], from.Content[i+1:]...)
				to.Content = append(to.Content, item)
				script.steps = append(script.steps, "move item")
			}
		}
	case 7:
		if len(seqs) > 0 {
			q := seqs[rng.Intn(len(seqs))]
			if len(q.Content) >= 2 {
				q.Content[0], q.Content[len(q.Content)-1] = q.Content[len(q.Content)-1], q.Content[0]
				script.steps = append(script.steps, "swap ends")
			}
		}
	case 8:
		m := maps[rng.Intn(len(maps))]
		if len(m.Content) >= 4 {
			m.Content[0], m.Content[1], m.Content[len(m.Content)-2], m.Content[len(m.Content)-1] = m.Content[len(m.Content)-2], m.Content[len(m.Content)-1], m.Content[0], m.Content[1]
			script.steps = append(script.steps, "swap pairs")
		}
	}
}

func checkRandomSplice(t *testing.T, fixture string, seed int64) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	base := fixture
	switch rng.Intn(3) {
	case 1:
		base = strings.ReplaceAll(base, "\n", "\r\n")
	case 2:
		base = "\ufeff" + base
	}
	docs, err := decodeConfigStream([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	script := &randomScript{}
	for n := 1 + rng.Intn(3); n > 0; n-- {
		applyRandomEdit(rng, docs[0].Content[0], script)
	}
	before := spliceFallbackCount.Load()
	var out []byte
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Fatalf("seed %d %v panicked: %v\n%s", seed, script.steps, recovered, base)
			}
		}()
		out, err = renderConfigDocument([]byte(base), docs[0])
	}()
	if err != nil {
		t.Fatalf("seed %d %v: %v\n%s", seed, script.steps, err, base)
	}
	check, err := decodeConfigStream(out)
	if err != nil || len(check) != len(docs) || !nodesEquivalent(check[0], docs[0]) {
		t.Fatalf("seed %d %v: the result is not the desired document (%v)\n--- base\n%s\n--- out\n%s", seed, script.steps, err, base, out)
	}
	if script.deletes || spliceFallbackCount.Load() != before {
		return
	}
	want, got := commentCounts(base), commentCounts(string(out))
	for comment, count := range want {
		if got[comment] != count {
			t.Fatalf("seed %d %v: comment %q appears %d times, want %d\n--- base\n%s\n--- out\n%s", seed, script.steps, comment, got[comment], count, base, out)
		}
	}
	for comment, count := range got {
		if want[comment] != count {
			t.Fatalf("seed %d %v: comment %q appears %d times, want %d\n--- base\n%s\n--- out\n%s", seed, script.steps, comment, count, want[comment], base, out)
		}
	}
}

func TestSpliceRandomEditsNeverPanicAndKeepEveryComment(t *testing.T) {
	for index, fixture := range spliceRandomFixtures {
		for seed := int64(0); seed < 1500; seed++ {
			checkRandomSplice(t, fixture, seed*10+int64(index))
		}
	}
}

func FuzzSpliceEdits(f *testing.F) {
	for seed := int64(0); seed < 8; seed++ {
		f.Add(uint8(seed), seed)
	}
	f.Fuzz(func(t *testing.T, fixture uint8, seed int64) {
		checkRandomSplice(t, spliceRandomFixtures[int(fixture)%len(spliceRandomFixtures)], seed)
	})
}

func TestSpliceRandomRegressionSeeds(t *testing.T) {
	// Seeds that once produced a duplicated or lost comment.
	for _, seed := range []int64{65183} {
		checkRandomSplice(t, spliceRandomFixtures[int(seed%10)], seed)
	}
}
