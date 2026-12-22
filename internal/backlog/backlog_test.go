package backlog

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustParse(t *testing.T, b []byte) *Document {
	t.Helper()
	d, probs := Parse(b)
	if d == nil {
		t.Fatal("Parse returned nil document")
	}
	for _, p := range probs {
		t.Logf("problem: line %d: %s", p.Line, p.Msg)
	}
	return d
}

func noteText(it *Item, key string) (string, bool) {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text, true
		}
	}
	return "", false
}

func TestStatusTitleAndParse(t *testing.T) {
	cases := []struct {
		s     Status
		title string
	}{
		{NeedsDecision, "Needs decision"},
		{Ready, "Ready"},
		{InProgress, "In progress"},
		{InReview, "In review"},
		{Blocked, "Blocked"},
		{Done, "Done"},
	}
	for _, c := range cases {
		if got := c.s.Title(); got != c.title {
			t.Errorf("%d.Title() = %q, want %q", c.s, got, c.title)
		}
		for _, in := range []string{c.title, strings.ToUpper(c.title), strings.ToLower(c.title), "  " + c.title + " "} {
			got, ok := ParseStatus(in)
			if !ok || got != c.s {
				t.Errorf("ParseStatus(%q) = %v, %v; want %v", in, got, ok, c.s)
			}
		}
	}
	for _, bad := range []string{"", "Notes", "Ready now", "In-progress"} {
		if _, ok := ParseStatus(bad); ok {
			t.Errorf("ParseStatus(%q) ok, want false", bad)
		}
	}
}

func TestParseSpecExample(t *testing.T) {
	src := readFixture(t, "spec.md")
	d, probs := Parse(src)
	if len(probs) != 0 {
		t.Fatalf("problems: %+v", probs)
	}
	items := d.Items()
	if len(items) != 7 {
		t.Fatalf("got %d items, want 7", len(items))
	}
	wantOrder := []struct {
		id     string
		status Status
	}{
		{"D-4", NeedsDecision}, {"T-12", Ready}, {"T-9", InProgress}, {"T-11", InReview},
		{"T-7", Blocked}, {"D-2", Done}, {"T-5", Done},
	}
	for i, w := range wantOrder {
		if items[i].ID != w.id || items[i].Status != w.status {
			t.Errorf("item %d = %s/%v, want %s/%v", i, items[i].ID, items[i].Status, w.id, w.status)
		}
	}

	d4 := d.Find("D-4")
	if d4 == nil {
		t.Fatal("D-4 not found")
	}
	if d4.Kind != 'D' || d4.Num != 4 || d4.Priority != 1 || !slices.Equal(d4.Tags, []string{"security"}) {
		t.Errorf("D-4 tokens: %+v", d4)
	}
	if d4.Title != "Move billing_sync service-account password out of the pkg build scripts" {
		t.Errorf("D-4 title = %q", d4.Title)
	}
	if len(d4.Notes) != 3 {
		t.Fatalf("D-4 notes = %+v", d4.Notes)
	}
	for i, k := range []string{"Context", "Options", "Recommendation"} {
		if d4.Notes[i].Key != k {
			t.Errorf("D-4 note %d key = %q, want %q", i, d4.Notes[i].Key, k)
		}
	}
	if d4.Notes[2].Text != "(b), nothing secret ever lands on the build Mac." {
		t.Errorf("D-4 recommendation = %q", d4.Notes[2].Text)
	}
	if len(d4.Body) != 0 {
		t.Errorf("D-4 raw body = %q", d4.Body)
	}

	t12 := d.Find("T-12")
	if t12 == nil {
		t.Fatal("T-12 not found")
	}
	if t12.Title != "Add uv.lock to acme_api backend" || t12.Owner != "agent" || t12.Size != "s" ||
		t12.Priority != 2 || !slices.Equal(t12.Tags, []string{"deps"}) || t12.Checked {
		t.Errorf("T-12 = %+v", t12)
	}

	t11 := d.Find("T-11")
	if br, ok := noteText(t11, "Branch"); !ok || br != "baton/T-11" {
		t.Errorf("T-11 Branch = %q, %v", br, ok)
	}
	if t11.Title != "Add golangci-lint config" || t11.Priority != 3 || t11.Owner != "agent" {
		t.Errorf("T-11 = %+v", t11)
	}
	t7 := d.Find("T-7")
	if bl, _ := noteText(t7, "Blocked"); bl != "needs db_backupoperator grant (DBA)" {
		t.Errorf("T-7 Blocked = %q", bl)
	}
	t5 := d.Find("T-5")
	if ev, _ := noteText(t5, "Evidence"); ev != "`baton check` green, commit abc123" || !t5.Checked {
		t.Errorf("T-5 = %+v", t5)
	}
	if d.NextNum('T') != 13 || d.NextNum('D') != 5 {
		t.Errorf("NextNum T=%d D=%d", d.NextNum('T'), d.NextNum('D'))
	}
	if got := d.Bytes(); !bytes.Equal(got, src) {
		t.Errorf("round trip differs:\n%s", got)
	}
}

func TestRoundTripPreservesUnknownContent(t *testing.T) {
	src := readFixture(t, "odd.md")
	d := mustParse(t, src)
	if got := d.Bytes(); !bytes.Equal(got, src) {
		t.Fatalf("unmodified round trip differs:\n%s", got)
	}
	ids := []string{}
	for _, it := range d.Items() {
		ids = append(ids, it.ID)
	}
	if !slices.Equal(ids, []string{"T-3", "T-4", "T-1"}) {
		t.Fatalf("items = %v", ids)
	}
	t3 := d.Find("T-3")
	if !slices.Equal(t3.Body, []string{"  deeply indented body line"}) {
		t.Errorf("T-3 body = %q", t3.Body)
	}
	if c, _ := noteText(t3, "Context"); c != "why we do it" {
		t.Errorf("T-3 context = %q", c)
	}
	// IDs outside status sections still reserve numbers.
	if n := d.NextNum('T'); n != 100 {
		t.Errorf("NextNum(T) = %d, want 100", n)
	}

	// Modify one item: everything else stays byte-for-byte.
	if err := d.SetNote("T-4", "Blocked", "waiting on vendor"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(string(src), "- [ ] T-4 Second task\n", "- [ ] T-4 Second task  Blocked: waiting on vendor\n", 1)
	if got := string(d.Bytes()); got != want {
		t.Fatalf("after SetNote:\n%s\nwant:\n%s", got, want)
	}
}

func TestCRLFPreserved(t *testing.T) {
	src := []byte(strings.ReplaceAll(string(readFixture(t, "spec.md")), "\n", "\r\n"))
	d := mustParse(t, src)
	if got := d.Bytes(); !bytes.Equal(got, src) {
		t.Fatalf("CRLF round trip differs: %q", got)
	}
	if t11 := d.Find("T-11"); t11 == nil || strings.Contains(t11.Title, "\r") {
		t.Fatalf("T-11 title has CR: %+v", t11)
	}
	if br, _ := noteText(d.Find("T-11"), "Branch"); br != "baton/T-11" {
		t.Fatalf("Branch with CRLF = %q", br)
	}
	d.Add(Item{Kind: 'T', Title: "New one", Status: Ready})
	if err := d.Move("T-9", Done); err != nil {
		t.Fatal(err)
	}
	out := d.Bytes()
	if bytes.Contains(bytes.ReplaceAll(out, []byte("\r\n"), nil), []byte("\n")) {
		t.Fatalf("bare LF introduced: %q", out)
	}
	if !bytes.Contains(out, []byte("- [ ] T-13 New one\r\n")) || !bytes.Contains(out, []byte("- [x] T-9 Pin LDAPS CA in auth_gateway p1 #security @owner\r\n")) {
		t.Fatalf("new lines missing CRLF: %q", out)
	}
}

func TestTrailingNewlineAbsencePreserved(t *testing.T) {
	src := []byte("# Backlog\n\n## Ready\n- [ ] T-1 Only item")
	d := mustParse(t, src)
	if got := d.Bytes(); !bytes.Equal(got, src) {
		t.Fatalf("round trip = %q", got)
	}
	d.Add(Item{Kind: 'T', Title: "Second", Status: Ready})
	want := "# Backlog\n\n## Ready\n- [ ] T-1 Only item\n- [ ] T-2 Second"
	if got := string(d.Bytes()); got != want {
		t.Fatalf("after Add = %q, want %q", got, want)
	}
}

func TestDuplicateIDsReported(t *testing.T) {
	src := []byte("# Backlog\n\n## Ready\n- [ ] T-1 First\n- [ ] T-2 Other\n\n## Done\n- [x] T-1 Second copy\n")
	d, probs := Parse(src)
	if len(probs) != 1 || probs[0].Line != 8 || !strings.Contains(probs[0].Msg, "T-1") {
		t.Fatalf("problems = %+v", probs)
	}
	if len(d.Items()) != 3 {
		t.Fatalf("items = %d, want 3 (both copies kept)", len(d.Items()))
	}
	if got := d.Bytes(); !bytes.Equal(got, src) {
		t.Fatalf("duplicates were changed: %q", got)
	}
	if err := d.Move("T-1", InProgress); err == nil {
		t.Fatal("Move on duplicated ID succeeded, want error")
	}
	if got := d.Bytes(); !bytes.Equal(got, src) {
		t.Fatalf("failed Move changed the document: %q", got)
	}
	if got := d.Problems(); len(got) != 1 {
		t.Fatalf("Problems() = %+v", got)
	}
}

func TestAddAssignsNextID(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		reserved map[Kind]int
		kind     Kind
		want     string
	}{
		{"reserved beats file", "## Ready\n- [ ] T-3 a\n", map[Kind]int{'T': 40}, 'T', "T-41"},
		{"file beats reserved", "## Ready\n- [ ] T-50 a\n", map[Kind]int{'T': 40}, 'T', "T-51"},
		{"kinds independent", "## Ready\n- [ ] T-50 a\n", map[Kind]int{'T': 40}, 'D', "D-1"},
		{"decision reserved", "", map[Kind]int{'D': 7}, 'D', "D-8"},
		{"empty", "", nil, 'T', "T-1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := mustParse(t, []byte(c.src))
			for k, v := range c.reserved {
				d.ReservedMax[k] = v
			}
			st := Ready
			if c.kind == 'D' {
				st = NeedsDecision
			}
			it := d.Add(Item{Kind: c.kind, Title: "added", Status: st, Priority: 2, Tags: []string{"x"}, Owner: "agent", Size: "s"})
			if it.ID != c.want {
				t.Fatalf("ID = %s, want %s", it.ID, c.want)
			}
			if d.Find(c.want) != it {
				t.Fatal("Find does not return the added item")
			}
			wantLine := fmt.Sprintf("- [ ] %s added p2 #x @agent size:s\n", c.want)
			if !strings.Contains(string(d.Bytes()), wantLine) {
				t.Fatalf("rendered:\n%s\nmissing %q", d.Bytes(), wantLine)
			}
			// Reparse gives the same item.
			d2 := mustParse(t, d.Bytes())
			got := d2.Find(c.want)
			if got == nil || got.Title != "added" || got.Status != st || got.Owner != "agent" {
				t.Fatalf("reparsed = %+v", got)
			}
		})
	}
}

func TestAddAppendsToSectionEnd(t *testing.T) {
	src := "# Backlog\n\n## Ready\n- [ ] T-1 a\n  body\n- [ ] T-2 b\n\nText.\n\n## Done\n"
	d := mustParse(t, []byte(src))
	d.Add(Item{Kind: 'T', Title: "c", Status: Ready})
	want := "# Backlog\n\n## Ready\n- [ ] T-1 a\n  body\n- [ ] T-2 b\n- [ ] T-3 c\n\nText.\n\n## Done\n"
	if got := string(d.Bytes()); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestMoveCreatesMissingSection(t *testing.T) {
	cases := []struct {
		name string
		src  string
		id   string
		to   Status
		want string
	}{
		{
			"between existing",
			"# Backlog\n\n## Ready\n- [ ] T-1 a\n- [ ] T-2 b\n\n## Done\n- [x] T-0 z\n",
			"T-2", Blocked,
			"# Backlog\n\n## Ready\n- [ ] T-1 a\n\n## Blocked\n- [ ] T-2 b\n\n## Done\n- [x] T-0 z\n",
		},
		{
			"after last known before unknown",
			"# Backlog\n\n## Ready\n- [ ] T-1 a\n\n## Notes\nfree\n",
			"T-1", Done,
			"# Backlog\n\n## Ready\n\n## Done\n- [x] T-1 a\n\n## Notes\nfree\n",
		},
		{
			"at end of file",
			"## Ready\n- [ ] T-1 a\n- [ ] T-2 b\n",
			"T-1", InReview,
			"## Ready\n- [ ] T-2 b\n\n## In review\n- [ ] T-1 a\n",
		},
		{
			"before first",
			"## Done\n- [x] T-1 a\n",
			"T-1", NeedsDecision,
			"## Needs decision\n- [ ] T-1 a\n\n## Done\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := mustParse(t, []byte(c.src))
			if err := d.Move(c.id, c.to); err != nil {
				t.Fatal(err)
			}
			if got := string(d.Bytes()); got != c.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, c.want)
			}
			it := d.Find(c.id)
			if it.Status != c.to || it.Checked != (c.to == Done) {
				t.Fatalf("item after move = %+v", it)
			}
			d2, probs := Parse([]byte(c.want))
			if len(probs) != 0 || d2.Find(c.id).Status != c.to {
				t.Fatalf("reparse: %+v %+v", probs, d2.Find(c.id))
			}
		})
	}
}

func TestMoveKeepsOriginalBytesWhenUnchanged(t *testing.T) {
	src := "## Ready\n- [ ] T-1 Weird   spacing p1   #a\n  free body\n\n## Blocked\n"
	d := mustParse(t, []byte(src))
	if err := d.Move("T-1", Blocked); err != nil {
		t.Fatal(err)
	}
	want := "## Ready\n\n## Blocked\n- [ ] T-1 Weird   spacing p1   #a\n  free body\n"
	if got := string(d.Bytes()); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestMoveUnknownID(t *testing.T) {
	d := mustParse(t, readFixture(t, "spec.md"))
	before := d.Bytes()
	for _, id := range []string{"T-404", "X-1", "", "D-12"} {
		if err := d.Move(id, Done); err == nil {
			t.Errorf("Move(%q) succeeded, want error", id)
		}
	}
	if err := d.Decide("T-404", "x", time.Now()); err == nil {
		t.Error("Decide on unknown ID succeeded")
	}
	if err := d.SetNote("T-404", "Context", "x"); err == nil {
		t.Error("SetNote on unknown ID succeeded")
	}
	if !bytes.Equal(before, d.Bytes()) {
		t.Fatal("document changed by failed ops")
	}
}

func TestDecideMovesToDoneWithDate(t *testing.T) {
	d := mustParse(t, readFixture(t, "spec.md"))
	day := time.Date(2026, 12, 19, 15, 4, 0, 0, time.UTC)
	if err := d.Decide("D-4", "(b) MDM secure variable", day); err != nil {
		t.Fatal(err)
	}
	it := d.Find("D-4")
	if it.Status != Done || !it.Checked {
		t.Fatalf("D-4 = %+v", it)
	}
	if dec, _ := noteText(it, "Decision"); dec != "(b) MDM secure variable (2026-12-19)" {
		t.Fatalf("Decision = %q", dec)
	}
	out := string(d.Bytes())
	wantBlock := "- [x] T-5 Add golangci-lint config p3 #quality  Evidence: `baton check` green, commit abc123\n" +
		"- [x] D-4 Move billing_sync service-account password out of the pkg build scripts p1 #security  Decision: (b) MDM secure variable (2026-12-19)\n" +
		"  Context: password is hardcoded in 2 scripts; repo held without a commit because of it.\n" +
		"  Options: (a) macOS Keychain via go-keyring at build time; (b) MDM secure variable at install time.\n" +
		"  Recommendation: (b), nothing secret ever lands on the build Mac.\n"
	if !strings.HasSuffix(out, wantBlock) {
		t.Fatalf("output:\n%s", out)
	}
	if !strings.Contains(out, "## Needs decision\n\n## Ready") {
		t.Fatalf("Needs decision section not left empty:\n%s", out)
	}
	// Re-parsing keeps the notes.
	d2 := mustParse(t, []byte(out))
	if n := len(d2.Find("D-4").Notes); n != 4 {
		t.Fatalf("reparsed notes = %d", n)
	}
}

func TestDecideOnTaskAllowed(t *testing.T) {
	d := mustParse(t, readFixture(t, "spec.md"))
	if err := d.Decide("T-7", "drop it", time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	it := d.Find("T-7")
	if it.Status != Done || !it.Checked {
		t.Fatalf("T-7 = %+v", it)
	}
	if dec, _ := noteText(it, "Decision"); dec != "drop it (2026-12-20)" {
		t.Fatalf("Decision = %q", dec)
	}
	if bl, _ := noteText(it, "Blocked"); bl == "" {
		t.Fatal("existing Blocked note dropped")
	}
}

func TestSetNote(t *testing.T) {
	d := mustParse(t, readFixture(t, "spec.md"))
	if err := d.SetNote("T-11", "Branch", "baton/T-11-v2"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetNote("T-12", "Context", "lockfile missing"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetNote("T-7", "Blocked", ""); err != nil {
		t.Fatal(err)
	}
	if err := d.SetNote("T-12", "Bogus", "x"); err == nil {
		t.Fatal("unknown key accepted")
	}
	out := string(d.Bytes())
	for _, want := range []string{
		"- [ ] T-11 Add golangci-lint config p3 #quality @agent  Branch: baton/T-11-v2\n",
		"- [ ] T-12 Add uv.lock to acme_api backend p2 #deps @agent size:s\n  Context: lockfile missing\n",
		"- [ ] T-7 Inventory app nightly backup p2 #ops\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestArchiveDoneKeeps30(t *testing.T) {
	var b strings.Builder
	b.WriteString("# Backlog\n\n## Ready\n- [ ] T-100 open\n\n## Done\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&b, "- [x] T-%d done %d\n", i, i)
		if i == 2 {
			b.WriteString("  Evidence: body of two\n")
		}
	}
	b.WriteString("\n## Notes\nkeep\n")
	d := mustParse(t, []byte(b.String()))
	removed := d.ArchiveDone(30)
	want := []string{"- [x] T-1 done 1", "- [x] T-2 done 2", "  Evidence: body of two", "- [x] T-3 done 3", "- [x] T-4 done 4", "- [x] T-5 done 5"}
	if !slices.Equal(removed, want) {
		t.Fatalf("removed = %q", removed)
	}
	done := 0
	for _, it := range d.Items() {
		if it.Status == Done {
			done++
		}
	}
	if done != 30 {
		t.Fatalf("done left = %d", done)
	}
	out := string(d.Bytes())
	if !strings.Contains(out, "## Done\n- [x] T-6 done 6\n") || !strings.HasSuffix(out, "- [x] T-35 done 35\n\n## Notes\nkeep\n") {
		t.Fatalf("output:\n%s", out)
	}
	if got := d.ArchiveDone(30); got != nil {
		t.Fatalf("second archive = %q", got)
	}
	// Archived numbers stay reserved within this document.
	if d.ReservedMax['T'] != 5 {
		t.Fatalf("ReservedMax[T] = %d, want 5", d.ReservedMax['T'])
	}
	if n := d.NextNum('T'); n != 101 {
		t.Fatalf("NextNum = %d", n)
	}
}

func TestEmptyFile(t *testing.T) {
	d, probs := Parse(nil)
	if len(probs) != 0 || len(d.Items()) != 0 {
		t.Fatalf("probs=%v items=%v", probs, d.Items())
	}
	if got := d.Bytes(); len(got) != 0 {
		t.Fatalf("Bytes of empty = %q", got)
	}
	if d.NextNum('T') != 1 {
		t.Fatalf("NextNum = %d", d.NextNum('T'))
	}
	it := d.Add(Item{Kind: 'T', Title: "first", Status: Ready})
	if it.ID != "T-1" {
		t.Fatalf("ID = %s", it.ID)
	}
	want := "# Backlog\n\n## Ready\n- [ ] T-1 first\n"
	if got := string(d.Bytes()); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNoSections(t *testing.T) {
	src := "# Backlog\n\nJust some notes, no sections.\n- [ ] T-5 stray item\n"
	d, probs := Parse([]byte(src))
	if len(probs) != 1 || probs[0].Line != 4 {
		t.Fatalf("problems = %+v", probs)
	}
	if len(d.Items()) != 0 {
		t.Fatalf("items = %+v", d.Items())
	}
	if got := string(d.Bytes()); got != src {
		t.Fatalf("round trip %q", got)
	}
	it := d.Add(Item{Kind: 'T', Title: "x", Status: Done})
	if it.ID != "T-6" {
		t.Fatalf("ID = %s (stray T-5 must reserve its number)", it.ID)
	}
	want := src + "\n## Done\n- [x] T-6 x\n"
	if got := string(d.Bytes()); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNewDocument(t *testing.T) {
	d := New()
	want := "# Backlog\n\n## Needs decision\n\n## Ready\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"
	if got := string(d.Bytes()); got != want {
		t.Fatalf("New() = %q", got)
	}
	d.Add(Item{Kind: 'D', Title: "Pick a DB", Status: NeedsDecision, Notes: []Note{{"Context", "c"}, {"Options", "o"}, {"Recommendation", "r"}}})
	want = "# Backlog\n\n## Needs decision\n- [ ] D-1 Pick a DB\n  Context: c\n  Options: o\n  Recommendation: r\n\n## Ready\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"
	if got := string(d.Bytes()); got != want {
		t.Fatalf("after add:\n%s", got)
	}
}

func TestTitleTokens(t *testing.T) {
	cases := []struct {
		line     string
		title    string
		prio     int
		tags     []string
		owner    string
		size, fp string
		notes    []Note
	}{
		{"- [ ] T-1 Fix C# build for foo@bar.com p2", "Fix C# build for foo@bar.com", 2, nil, "", "", "", nil},
		{"- [ ] T-1 Handle #hash and @agent mid-title", "Handle #hash and @agent mid-title", 0, nil, "", "", "", nil},
		{"- [ ] T-1 Ping @someone", "Ping", 0, nil, "someone", "", "", nil}, // any @handle names a person
		{"- [ ] T-1 Ping @Someone", "Ping @Someone", 0, nil, "", "", "", nil},
		{"- [ ] T-1 Email a@owner p3 #ops @owner", "Email a@owner", 3, []string{"ops"}, "owner", "", "", nil},
		{"- [ ] T-1 Thing p1 #a #b @agent size:m fp:0a1b", "Thing", 1, []string{"a", "b"}, "agent", "m", "0a1b", nil},
		{"- [ ] T-1 Not a size size:xl", "Not a size size:xl", 0, nil, "", "", "", nil},
		{"- [ ] T-1 Not a prio p4", "Not a prio p4", 0, nil, "", "", "", nil},
		{"- [ ] T-1 Fix Blocked: handling p2", "Fix Blocked: handling", 2, nil, "", "", "", nil},
		{"- [ ] T-1 A p1  Blocked: x  y  Evidence: e", "A", 1, nil, "", "", "", []Note{{"Blocked", "x  y"}, {"Evidence", "e"}}},
		{"- [ ] T-1  Blocked: only note", "", 0, nil, "", "", "", []Note{{"Blocked", "only note"}}},
		{"- [ ] T-1", "", 0, nil, "", "", "", nil},
	}
	for _, c := range cases {
		t.Run(c.line, func(t *testing.T) {
			src := "## Ready\n" + c.line + "\n"
			d, probs := Parse([]byte(src))
			if len(probs) != 0 {
				t.Fatalf("problems %+v", probs)
			}
			it := d.Find("T-1")
			if it == nil {
				t.Fatal("not parsed as item")
			}
			if it.Title != c.title || it.Priority != c.prio || !slices.Equal(it.Tags, c.tags) ||
				it.Owner != c.owner || it.Size != c.size || it.FP != c.fp || !slices.Equal(it.Notes, c.notes) {
				t.Fatalf("got %+v", it)
			}
			if got := string(d.Bytes()); got != src {
				t.Fatalf("round trip %q", got)
			}
		})
	}
}

func TestNonItemLinesStayRaw(t *testing.T) {
	cases := []string{
		"- [ ] T-x not a number",
		"- [ ] X-1 unknown kind",
		"-  [ ] T-1 two spaces",
		"- [-] T-1 odd box",
		"- [ ] T-1abc glued",
	}
	for _, line := range cases {
		src := "## Ready\n" + line + "\n"
		d, _ := Parse([]byte(src))
		if n := len(d.Items()); n != 0 {
			t.Errorf("%q parsed as %d items", line, n)
		}
		if got := string(d.Bytes()); got != src {
			t.Errorf("round trip %q", got)
		}
	}
}

func TestDirectFieldEditRerendersOnlyThatItem(t *testing.T) {
	src := readFixture(t, "spec.md")
	d := mustParse(t, src)
	d.Find("T-12").Owner = "owner"
	d.Find("T-12").Body = []string{"line with\nnewline"}
	want := strings.Replace(string(src),
		"- [ ] T-12 Add uv.lock to acme_api backend p2 #deps @agent size:s\n",
		"- [ ] T-12 Add uv.lock to acme_api backend p2 #deps @owner size:s\n  line with newline\n", 1)
	if got := string(d.Bytes()); got != want {
		t.Fatalf("got:\n%s", got)
	}
}

func TestRunAndFeedbackNotes(t *testing.T) {
	src := "## Ready\n\n- [ ] T-1 Task @agent  Branch: baton/T-1-task\n  Run: r-1-ab\n  Feedback: handle the empty case\n"
	d := mustParse(t, []byte(src))
	it := d.Find("T-1")
	want := []Note{{KeyBranch, "baton/T-1-task"}, {KeyRun, "r-1-ab"}, {KeyFeedback, "handle the empty case"}}
	if !slices.Equal(it.Notes, want) || len(it.Body) != 0 {
		t.Fatalf("notes = %+v body = %q", it.Notes, it.Body)
	}
	if err := d.SetNote("T-1", KeyRun, "r-2-cd"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetNote("T-1", KeyFeedback, ""); err != nil {
		t.Fatal(err)
	}
	if got := string(d.Bytes()); got != "## Ready\n\n- [ ] T-1 Task @agent  Branch: baton/T-1-task\n  Run: r-2-cd\n" {
		t.Fatalf("rendered:\n%s", got)
	}
}
