package loro

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The fixtures in testdata are synthetic histories with the fault
// RepairHistory repairs, made by testdata/make_fixtures.go on Loro 1.17.1:
// later versions refuse to import them. Peer 100 writes a base, the client
// (peer 150) edits, and the server (peer 200) writes an op made after that
// edit but stored with deps that lack it. The client's next edit (update1)
// depends on the server op, so it skips counters of peer 150. update2 is a
// later edit by peer 400. In counter_skip_other_content the client also
// inserts a list item, and peer 950 inserts one at the same position on top
// of the server op, so the repaired history orders the two items the other
// way.

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	must(t, err)
	return b
}

// loadFixtures imports the fixtures in order into a new document.
func loadFixtures(t *testing.T, names ...string) *LoroDoc {
	t.Helper()
	doc := NewLoroDoc()
	t.Cleanup(doc.Destroy)
	for _, name := range names {
		_, err := doc.Import(fixture(t, name))
		must(t, err)
	}
	return doc
}

// content is the deep value without empty root containers, as RepairHistory
// compares it.
func content(t *testing.T, doc *LoroDoc) map[string]any {
	t.Helper()
	v, ok := ValueAsAny(doc.GetDeepValue())
	if !ok {
		t.Fatal("deep value is not convertible")
	}
	out := map[string]any{}
	for k, v := range v.(map[string]any) {
		switch v := v.(type) {
		case map[string]any:
			if len(v) == 0 {
				continue
			}
		case []any:
			if len(v) == 0 {
				continue
			}
		}
		out[k] = v
	}
	return out
}

func assertSameContent(t *testing.T, got, want *LoroDoc) {
	t.Helper()
	if g, w := content(t, got), content(t, want); !reflect.DeepEqual(g, w) {
		t.Errorf("content = %v, want %v", g, w)
	}
}

func assertSameVersion(t *testing.T, got, want *LoroDoc) {
	t.Helper()
	g, w := got.OplogVv(), want.OplogVv()
	defer g.Destroy()
	defer w.Destroy()
	if !g.Eq(w) {
		t.Errorf("oplog version vector differs")
	}
}

func repair(t *testing.T, doc *LoroDoc, keepContent bool, updates ...[]byte) RepairResult {
	t.Helper()
	res, err := doc.RepairHistory(keepContent, updates...)
	must(t, err)
	if res.Doc != nil {
		t.Cleanup(res.Doc.Destroy)
	}
	return res
}

func assertResult(t *testing.T, res RepairResult, repaired uint64, contentKept bool) {
	t.Helper()
	if res.Doc == nil {
		t.Fatal("Doc is nil")
	}
	if res.Repaired != repaired || res.ContentKept != contentKept || res.Pending {
		t.Errorf("result = {Repaired: %d, ContentKept: %v, Pending: %v}, want {%d, %v, false}",
			res.Repaired, res.ContentKept, res.Pending, repaired, contentKept)
	}
}

func updates(t *testing.T, name string) [][]byte {
	return [][]byte{fixture(t, name+".update1.bin"), fixture(t, name+".update2.bin")}
}

// The fixtures show the fault, and Loro's refusal reads the way
// missing_predecessor in loro-go/src/repair.rs parses it. If a Loro upgrade
// changes the text, update the parser with this test.
func TestRepairHistory_RefusalText(t *testing.T) {
	for name, want := range map[string]string{
		"counter_skip":               "Invalid change 1@150: its deps do not include 0@150 in their causal history, so it skips counters of its peer",
		"counter_skip_other_content": "Invalid change 2@150: its deps do not include 1@150 in their causal history, so it skips counters of its peer",
	} {
		t.Run(name, func(t *testing.T) {
			doc := loadFixtures(t, name+".base.bin")
			_, err := doc.Import(fixture(t, name+".update1.bin"))
			if !errors.Is(err, ErrLoroErrorDecodeError) || !strings.Contains(err.Error(), want) {
				t.Fatalf("import error = %v, want a DecodeError containing %q", err, want)
			}
		})
	}
}

func TestRepairHistory_Snapshot(t *testing.T) {
	src := loadFixtures(t, "counter_skip.snapshot.bin")
	must(t, src.SetPeerId(4242))
	res := repair(t, src, false)
	assertResult(t, res, 1, false)
	assertSameContent(t, res.Doc, src)
	assertSameVersion(t, res.Doc, src)
	if got := res.Doc.PeerId(); got != 4242 {
		t.Errorf("peer ID = %d, want 4242", got)
	}
}

func TestRepairHistory_Updates(t *testing.T) {
	src := loadFixtures(t, "counter_skip.base.bin")
	res := repair(t, src, false, updates(t, "counter_skip")...)
	assertResult(t, res, 1, false)
	want := loadFixtures(t, "counter_skip.snapshot.bin")
	assertSameContent(t, res.Doc, want)
	assertSameVersion(t, res.Doc, want)
}

func TestRepairHistory_ContentDiffers(t *testing.T) {
	const name = "counter_skip_other_content"
	want := loadFixtures(t, name+".snapshot.bin")
	for _, tc := range []struct {
		desc    string
		files   []string
		updates [][]byte
	}{
		{"snapshot", []string{name + ".snapshot.bin"}, nil},
		{"updates", []string{name + ".base.bin"}, updates(t, name)},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			src := loadFixtures(t, tc.files...)
			if _, err := src.RepairHistory(false, tc.updates...); !errors.Is(err, ErrRepairContentDiffers) {
				t.Fatalf("keepContent false: error = %v, want ErrRepairContentDiffers", err)
			}
			res := repair(t, src, true, tc.updates...)
			assertResult(t, res, 1, true)
			assertSameContent(t, res.Doc, want)
			assertSameVersion(t, res.Doc, want)
		})
	}
}

// A kept document's state is not what its history replays to. This pins
// the limits RepairHistory documents.
func TestRepairHistory_ContentKeptLimits(t *testing.T) {
	src := loadFixtures(t, "counter_skip_other_content.snapshot.bin")
	res := repair(t, src, true)
	kept := res.Doc
	items := func(doc *LoroDoc) []any { return content(t, doc)["items"].([]any) }
	if got := items(kept); !reflect.DeepEqual(got, []any{"client item", "second item", "one", "two"}) {
		t.Fatalf("kept items = %v", got)
	}

	// Loading the full history shows the replayed order.
	full := NewLoroDoc()
	defer full.Destroy()
	empty := NewVersionVector()
	defer empty.Destroy()
	b, err := kept.Export(UpdatesMode(empty))
	must(t, err)
	_, err = full.Import(b)
	must(t, err)
	if got := items(full); !reflect.DeepEqual(got, []any{"second item", "client item", "one", "two"}) {
		t.Fatalf("replayed items = %v", got)
	}

	// An unrepaired copy deletes its first item, "client item". Loro places
	// the delete by position in the repaired history, where "second item" is
	// first: a copy that loaded the full history removes that one, while
	// the kept document removes the item it shows first.
	old := src.Fork()
	defer old.Destroy()
	must(t, old.SetPeerId(700))
	must(t, old.GetList(AsContainerId("items")).Delete(0, 1))
	old.Commit()
	vv := kept.OplogVv()
	defer vv.Destroy()
	del, err := old.Export(UpdatesMode(vv))
	must(t, err)
	for _, doc := range []*LoroDoc{kept, full} {
		_, err = doc.Import(del)
		must(t, err)
	}
	if got := items(old); !reflect.DeepEqual(got, []any{"second item", "one", "two"}) {
		t.Errorf("unrepaired copy items = %v", got)
	}
	if got := items(kept); !reflect.DeepEqual(got, []any{"second item", "one", "two"}) {
		t.Errorf("kept items = %v", got)
	}
	if got := items(full); !reflect.DeepEqual(got, []any{"client item", "one", "two"}) {
		t.Errorf("full history items = %v", got)
	}

	// A checkout away and back shows what the history says.
	at := NewVersionVector()
	defer at.Destroy()
	at.SetEnd(Id{Peer: 100, Counter: 3})
	f := kept.VvToFrontiers(at)
	defer f.Destroy()
	must(t, kept.Checkout(f))
	kept.CheckoutToLatest()
	assertSameContent(t, kept, full)
}

func TestRepairHistory_SecondRunFindsNothing(t *testing.T) {
	src := loadFixtures(t, "counter_skip.snapshot.bin")
	res := repair(t, src, false)
	again := repair(t, res.Doc, false)
	if again.Doc != nil || again.Repaired != 0 {
		t.Errorf("second run = {Doc: %v, Repaired: %d}, want nil and 0", again.Doc, again.Repaired)
	}
}

func TestRepairHistory_HealthyDocument(t *testing.T) {
	doc, m := newDocWithMap(t)
	defer doc.Destroy()
	must(t, m.InsertAny("k", "v"))
	doc.Commit()
	res := repair(t, doc, false)
	if res.Doc != nil || res.Repaired != 0 {
		t.Errorf("result = {Doc: %v, Repaired: %d}, want nil and 0", res.Doc, res.Repaired)
	}

	// With updates the result is a new document, even when nothing is wrong.
	other := doc.Fork()
	defer other.Destroy()
	must(t, other.GetMap(AsContainerId("data")).InsertAny("k2", "v2"))
	other.Commit()
	vv := doc.OplogVv()
	defer vv.Destroy()
	update, err := other.Export(UpdatesMode(vv))
	must(t, err)
	res = repair(t, doc, false, update)
	assertResult(t, res, 0, false)
	assertSameContent(t, res.Doc, other)
	if _, ok := content(t, doc)["data"]; ok {
		t.Error("the source document took the update")
	}
}

func TestRepairHistory_Unsupported(t *testing.T) {
	src := loadFixtures(t, "counter_skip.snapshot.bin")

	frontiers := src.OplogFrontiers()
	defer frontiers.Destroy()
	b, err := src.Export(ShallowSnapshotMode(frontiers))
	must(t, err)
	shallow := NewLoroDoc()
	defer shallow.Destroy()
	_, err = shallow.Import(b)
	must(t, err)
	if !shallow.IsShallow() {
		t.Fatal("document is not shallow")
	}
	if _, err := shallow.RepairHistory(false); !errors.Is(err, ErrRepairUnsupported) {
		t.Errorf("shallow: error = %v, want ErrRepairUnsupported", err)
	}

	vv := NewVersionVector()
	defer vv.Destroy()
	vv.SetEnd(Id{Peer: 100, Counter: 3})
	at := src.VvToFrontiers(vv)
	defer at.Destroy()
	must(t, src.Checkout(at))
	if _, err := src.RepairHistory(false); !errors.Is(err, ErrRepairUnsupported) {
		t.Errorf("detached: error = %v, want ErrRepairUnsupported", err)
	}
}

func TestRepairHistory_UpdateRefusedForAnotherReason(t *testing.T) {
	src := loadFixtures(t, "counter_skip.base.bin")
	if _, err := src.RepairHistory(false, []byte("not an update")); !errors.Is(err, ErrRepairImport) {
		t.Errorf("error = %v, want ErrRepairImport", err)
	}
}

// The repaired history is one Loro accepts as a whole.
func TestRepairHistory_FullHistoryImports(t *testing.T) {
	src := loadFixtures(t, "counter_skip.snapshot.bin")
	res := repair(t, src, false)
	empty := NewVersionVector()
	defer empty.Destroy()
	b, err := res.Doc.Export(UpdatesMode(empty))
	must(t, err)
	doc := NewLoroDoc()
	defer doc.Destroy()
	_, err = doc.Import(b)
	must(t, err)
	assertSameContent(t, doc, src)
	assertSameVersion(t, doc, src)
}

func TestRepairHistory_SyncsWithUnrepairedCopy(t *testing.T) {
	old := loadFixtures(t, "counter_skip.snapshot.bin")
	res := repair(t, old, false)
	repaired := res.Doc

	must(t, old.SetPeerId(600))
	must(t, old.GetMap(AsContainerId("data")).InsertAny("from-old", "x"))
	old.Commit()
	must(t, repaired.GetMap(AsContainerId("data")).InsertAny("from-repaired", "y"))
	repaired.Commit()

	exchange := func(from, to *LoroDoc) {
		t.Helper()
		vv := to.OplogVv()
		defer vv.Destroy()
		b, err := from.Export(UpdatesMode(vv))
		must(t, err)
		_, err = to.Import(b)
		must(t, err)
	}
	exchange(old, repaired)
	exchange(repaired, old)
	assertSameContent(t, repaired, old)
	assertSameVersion(t, repaired, old)
	data := content(t, repaired)["data"].(map[string]any)
	if data["from-old"] != "x" || data["from-repaired"] != "y" {
		t.Errorf("data = %v", data)
	}

	// A snapshot brings the moved change with its other deps.
	for _, pair := range [][2]*LoroDoc{{old, repaired}, {repaired, old}} {
		b, err := pair[0].Export(SnapshotMode())
		must(t, err)
		if _, err := pair[1].Import(b); !errors.Is(err, ErrLoroErrorUsedOpId) {
			t.Errorf("snapshot import error = %v, want UsedOpId", err)
		}
	}
}

func TestRepairHistory_PendingChanges(t *testing.T) {
	src := loadFixtures(t, "counter_skip.snapshot.bin")
	must(t, src.SetPeerId(4242))

	// Peer 500 makes two edits; the source gets only the second, which
	// waits for the first.
	other := src.Fork()
	defer other.Destroy()
	must(t, other.SetPeerId(500))
	data := other.GetMap(AsContainerId("data"))
	must(t, data.InsertAny("first", "1"))
	other.Commit()
	must(t, data.InsertAny("second", "2"))
	other.Commit()
	span := func(start, end int32) []byte {
		b, err := other.ExportUpdatesInRange([]IdSpan{{Peer: 500, Counter: CounterSpan{Start: start, End: end}}})
		must(t, err)
		return b
	}
	first, second := span(0, 1), span(1, 2)
	_, err := src.Import(second)
	must(t, err)

	res := repair(t, src, false)
	if res.Repaired != 1 || !res.Pending {
		t.Fatalf("result = {Repaired: %d, Pending: %v}, want 1 and true", res.Repaired, res.Pending)
	}
	if got := res.Doc.PeerId(); got != 4242 {
		t.Errorf("peer ID = %d, want 4242", got)
	}
	_, err = res.Doc.Import(first)
	must(t, err)
	assertSameContent(t, res.Doc, other)

	// An update that imports but waits is reported too.
	src = loadFixtures(t, "counter_skip.base.bin")
	res = repair(t, src, false, append(updates(t, "counter_skip"), second)...)
	if res.Repaired != 1 || !res.Pending {
		t.Errorf("with a waiting update: result = {Repaired: %d, Pending: %v}, want 1 and true", res.Repaired, res.Pending)
	}
}

// A change that hides its predecessor is only repaired once it is in the
// document. Arriving in the same update as the change it hides, it is not.
func TestRepairHistory_FaultInsideUpdate(t *testing.T) {
	bad := loadFixtures(t, "counter_skip.snapshot.bin")
	vv := NewVersionVector()
	defer vv.Destroy()
	vv.SetEnd(Id{Peer: 100, Counter: 3})
	vv.SetEnd(Id{Peer: 150, Counter: 1})
	at := bad.VvToFrontiers(vv)
	defer at.Destroy()
	src, err := bad.ForkAt(at)
	must(t, err)
	defer src.Destroy()
	update, err := bad.ExportUpdatesInRange([]IdSpan{
		{Peer: 200, Counter: CounterSpan{Start: 0, End: 1}},
		{Peer: 150, Counter: CounterSpan{Start: 1, End: 2}},
	})
	must(t, err)
	if _, err := src.RepairHistory(false, update); !errors.Is(err, ErrRepairAmbiguous) {
		t.Errorf("error = %v, want ErrRepairAmbiguous", err)
	}
}
