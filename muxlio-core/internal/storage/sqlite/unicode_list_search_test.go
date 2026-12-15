package sqlite

import (
	"strings"
	"testing"
	"time"

	"github.com/muxlio/muxlio-core/internal/state"
)

// seedListSearchFixture stores a small set of runs and activation outputs in
// both stores. One run and one output use accented characters so the SQLite
// ASCII-only lower() would miss a case-insensitive match.
func seedListSearchFixture(mem *state.Memory, sql *Store, t *testing.T) {
	t.Helper()
	runs := []*state.Run{
		{ID: "run-équipe", WorkflowName: "Équipe", State: "succeeded",
			CreatedAt: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)},
		{ID: "run-pipeline", WorkflowName: "Deploy-Pipeline", State: "succeeded",
			CreatedAt: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)},
		{ID: "run-café", WorkflowName: "café", State: "failed",
			CreatedAt: time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC)},
	}
	for _, run := range runs {
		if err := mem.CreateRun(run); err != nil {
			t.Fatal(err)
		}
		if err := sql.CreateRun(run); err != nil {
			t.Fatal(err)
		}
	}
	// Each run gets one activation that persists a single output.
	specs := []struct {
		runID, node, port, path, mime string
	}{
		{"run-équipe", "summary", "résumé", "RÉSUMÉ.txt", "text/plain"},
		{"run-pipeline", "summary", "notes", "notes.md", "text/markdown"},
		{"run-café", "summary", "readme", "README.md", "text/markdown"},
	}
	for _, spec := range specs {
		act := state.Activation{ID: spec.runID + "-act", NodeID: spec.node, RunID: spec.runID, State: "running"}
		if err := mem.CreateActivation(&act); err != nil {
			t.Fatal(err)
		}
		if err := sql.CreateActivation(&act); err != nil {
			t.Fatal(err)
		}
		outputs := map[string]any{
			spec.port: map[string]any{
				"digest": "sha256:" + strings.Repeat("a", 64),
				"mime":   spec.mime,
				"path":   spec.path,
				"size":   float64(1024),
			},
		}
		if err := mem.PersistActivationOutputs(act.ID, outputs); err != nil {
			t.Fatal(err)
		}
		if err := sql.PersistActivationOutputs(act.ID, outputs); err != nil {
			t.Fatal(err)
		}
	}
}

func runIDs(page []*state.Run) []string {
	ids := make([]string, len(page))
	for i, r := range page {
		ids[i] = r.ID
	}
	return ids
}

func outputIDs(page []state.OutputEntry) []string {
	ids := make([]string, len(page))
	for i, e := range page {
		ids[i] = e.RunID
	}
	return ids
}

func assertListSearchParity(t *testing.T, mem *state.Memory, sql *Store, search, runSearch string) {
	t.Helper()
	for _, order := range []string{"", "created", "workflow"} {
		mpage, mtotal, _, err := mem.ListRunPage(0, 10, runSearch, "", order)
		if err != nil {
			t.Fatalf("memory run page err=%v search=%q", err, search)
		}
		spage, stotal, _, err := sql.ListRunPage(0, 10, runSearch, "", order)
		if err != nil {
			t.Fatalf("sqlite run page err=%v search=%q", err, search)
		}
		if mtotal != stotal {
			t.Fatalf("run total memory=%d sqlite=%d search=%q order=%q", mtotal, stotal, search, order)
		}
		mset := map[string]bool{}
		for _, id := range runIDs(mpage) {
			mset[id] = true
		}
		for _, id := range runIDs(spage) {
			if !mset[id] {
				t.Fatalf("sqlite run %q not in memory run page search=%q order=%q", id, search, order)
			}
		}
		if len(mset) != len(runIDs(spage)) {
			t.Fatalf("run page size memory=%d sqlite=%d search=%q order=%q mem=%v sql=%v",
				len(mset), len(runIDs(spage)), search, order, runIDs(mpage), runIDs(spage))
		}
	}
	mpage, err := mem.ListOutputPage("", 0, 10, search)
	if err != nil {
		t.Fatalf("memory output page err=%v", err)
	}
	spage, err := sql.ListOutputPage("", 0, 10, search)
	if err != nil {
		t.Fatalf("sqlite output page err=%v", err)
	}
	mset := map[string]bool{}
	for _, e := range mpage {
		mset[e.RunID] = true
	}
	for _, e := range spage {
		if !mset[e.RunID] {
			t.Fatalf("sqlite output %q not in memory output page search=%q", e.RunID, search)
		}
	}
	if len(mset) != len(spage) {
		t.Fatalf("output page size memory=%d sqlite=%d search=%q mem=%v sql=%v",
			len(mset), len(spage), search, outputIDs(mpage), outputIDs(spage))
	}
}

func TestListRunAndOutputUnicodeParity(t *testing.T) {
	mem := state.New()
	defer mem.Close()
	sql := openTemp(t)
	seedListSearchFixture(mem, sql, t)

	// Unfiltered rows must match on both stores first.
	assertListSearchParity(t, mem, sql, "", "")
	if _, total, _, err := mem.ListRunPage(0, 10, "", "", ""); err != nil || total != 3 {
		t.Fatalf("unfiltered run total=%d err=%v", total, err)
	}
	if outs, err := mem.ListOutputPage("", 0, 10, ""); err != nil || len(outs) != 3 {
		t.Fatalf("unfiltered outputs=%d err=%v", len(outs), err)
	}

	// The accented run name must match its lower-case search, and the accented
	// output path must match its lower-case search. SQLite's ASCII-only lower()
	// previously missed both.
	for _, search := range []string{"équipe", "résumé.txt", "café", "README.md"} {
		assertListSearchParity(t, mem, sql, search, search)
	}
	runs, total, _, err := sql.ListRunPage(0, 10, "équipe", "", "")
	if err != nil || total != 1 || len(runs) != 1 || runs[0].ID != "run-équipe" {
		t.Fatalf("équipe runs total=%d ids=%v err=%v", total, runIDs(runs), err)
	}
	outs, err := sql.ListOutputPage("", 0, 10, "résumé.txt")
	if err != nil || len(outs) != 1 || outs[0].RunID != "run-équipe" || outs[0].Path != "RÉSUMÉ.txt" {
		t.Fatalf("résumé.txt outputs=%v err=%v", outs, err)
	}
}

func TestListSearchPaginationMatchesMemory(t *testing.T) {
	mem := state.New()
	defer mem.Close()
	sql := openTemp(t)
	seedListSearchFixture(mem, sql, t)

	// A one-row page walks every match, including accented and empty searches.
	for _, search := range []string{"é", "e", "o", "r", ""} {
		var seen int
		var total int
		for offset := 0; offset < 10; offset++ {
			mpage, mtotal, _, err := mem.ListRunPage(offset, 1, search, "", "")
			if err != nil {
				t.Fatal(err)
			}
			spage, stotal, _, err := sql.ListRunPage(offset, 1, search, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if mtotal != stotal {
				t.Fatalf("run total memory=%d sqlite=%d search=%q offset=%d", mtotal, stotal, search, offset)
			}
			total = mtotal
			if len(mpage) != len(spage) {
				t.Fatalf("run page size memory=%d sqlite=%d search=%q offset=%d mem=%v sql=%v",
					len(mpage), len(spage), search, offset, runIDs(mpage), runIDs(spage))
			}
			for i := range mpage {
				if mpage[i].ID != spage[i].ID {
					t.Fatalf("run page[%d] memory=%q sqlite=%q search=%q offset=%d",
						i, mpage[i].ID, spage[i].ID, search, offset)
				}
			}
			seen += len(spage)
		}
		if seen != total {
			t.Fatalf("paged runs=%d total=%d search=%q", seen, total, search)
		}

		fullMem, err := mem.ListOutputPage("", 0, 10, search)
		if err != nil {
			t.Fatal(err)
		}
		fullSQL, err := sql.ListOutputPage("", 0, 10, search)
		if err != nil {
			t.Fatal(err)
		}
		var pagedMem, pagedSQL []state.OutputEntry
		for offset := 0; offset < 10; offset++ {
			mpage, err := mem.ListOutputPage("", offset, 1, search)
			if err != nil {
				t.Fatal(err)
			}
			spage, err := sql.ListOutputPage("", offset, 1, search)
			if err != nil {
				t.Fatal(err)
			}
			pagedMem = append(pagedMem, mpage...)
			pagedSQL = append(pagedSQL, spage...)
		}
		if strings.Join(outputIDs(pagedMem), ",") != strings.Join(outputIDs(fullMem), ",") {
			t.Fatalf("memory output pages search=%q paged=%v full=%v", search, outputIDs(pagedMem), outputIDs(fullMem))
		}
		if strings.Join(outputIDs(pagedSQL), ",") != strings.Join(outputIDs(fullSQL), ",") {
			t.Fatalf("sqlite output pages search=%q paged=%v full=%v", search, outputIDs(pagedSQL), outputIDs(fullSQL))
		}
		if !sameIDs(outputIDs(fullMem), outputIDs(fullSQL)) {
			t.Fatalf("output ids memory=%v sqlite=%v search=%q", outputIDs(fullMem), outputIDs(fullSQL), search)
		}
	}
}

func sameIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, id := range a {
		seen[id]++
	}
	for _, id := range b {
		seen[id]--
		if seen[id] < 0 {
			return false
		}
	}
	return true
}

func TestListSearchASCIIAndNoMatch(t *testing.T) {
	mem := state.New()
	defer mem.Close()
	sql := openTemp(t)
	seedListSearchFixture(mem, sql, t)

	// ASCII search and a search with no matches must agree.
	for _, search := range []string{"pipeline", "notes.md", "nonexistent", "zzz", "équipe-abc"} {
		assertListSearchParity(t, mem, sql, search, search)
	}
}

// Searching for a literal substring containing "%" or "_" must match the text
// literally. instr keeps the term literal (no LIKE wildcards), whereas a naive
// LIKE would treat "%" and "_" as pattern metacharacters.
func TestListSearchLiteralPercentAndUnderscore(t *testing.T) {
	mem := state.New()
	defer mem.Close()
	sql := openTemp(t)

	runs := []*state.Run{
		{ID: "run-percent", WorkflowName: "Build-100%", State: "succeeded",
			CreatedAt: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)},
		{ID: "run-underscore", WorkflowName: "Task v2.0_release", State: "succeeded",
			CreatedAt: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)},
	}
	for _, run := range runs {
		if err := mem.CreateRun(run); err != nil {
			t.Fatal(err)
		}
		if err := sql.CreateRun(run); err != nil {
			t.Fatal(err)
		}
	}
	outputs := []struct {
		runID, port, path string
	}{
		{"run-percent", "report", "report_100%.pdf"},
		{"run-underscore", "report", "report_a_b.pdf"},
	}
	for _, spec := range outputs {
		act := state.Activation{ID: spec.runID + "-act", NodeID: "summary", RunID: spec.runID, State: "running"}
		if err := mem.CreateActivation(&act); err != nil {
			t.Fatal(err)
		}
		if err := sql.CreateActivation(&act); err != nil {
			t.Fatal(err)
		}
		out := map[string]any{
			spec.port: map[string]any{
				"digest": "sha256:" + strings.Repeat("a", 64),
				"mime":   "application/pdf",
				"path":   spec.path,
				"size":   float64(2048),
			},
		}
		if err := mem.PersistActivationOutputs(act.ID, out); err != nil {
			t.Fatal(err)
		}
		if err := sql.PersistActivationOutputs(act.ID, out); err != nil {
			t.Fatal(err)
		}
	}

	// Both stores must match "%" and "_" literally.
	for _, search := range []string{"100%", "release", "report_%", "%_pdf", "report_a_b"} {
		mpage, mtotal, _, err := mem.ListRunPage(0, 10, search, "", "")
		if err != nil {
			t.Fatal(err)
		}
		spage, stotal, _, err := sql.ListRunPage(0, 10, search, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if mtotal != stotal {
			t.Fatalf("run total memory=%d sqlite=%d search=%q", mtotal, stotal, search)
		}
		mset := map[string]bool{}
		for _, r := range mpage {
			mset[r.ID] = true
		}
		for _, r := range spage {
			if !mset[r.ID] {
				t.Fatalf("sqlite run %q not in memory run page search=%q", r.ID, search)
			}
		}
		if len(mset) != len(spage) {
			t.Fatalf("run page size memory=%d sqlite=%d search=%q mem=%v sql=%v",
				len(mset), len(spage), search, runIDs(mpage), runIDs(spage))
		}
		opage, err := mem.ListOutputPage("", 0, 10, search)
		if err != nil {
			t.Fatal(err)
		}
		ospage, err := sql.ListOutputPage("", 0, 10, search)
		if err != nil {
			t.Fatal(err)
		}
		if len(opage) != len(ospage) {
			t.Fatalf("output page size memory=%d sqlite=%d search=%q mem=%v sql=%v",
				len(opage), len(ospage), search, outputIDs(opage), outputIDs(ospage))
		}
	}
}

// A search term containing a literal percent must not match an unrelated
// numeric suffix the way a LIKE wildcard would.
func TestListSearchLiteralPercentDoesNotWildcard(t *testing.T) {
	mem := state.New()
	defer mem.Close()
	sql := openTemp(t)

	// "release-100" would match a LIKE pattern of %100%. It must not match the
	// literal search "100%". "Build-100%" contains that substring.
	for _, run := range []*state.Run{
		{ID: "run-100", WorkflowName: "release-100", State: "succeeded",
			CreatedAt: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)},
		{ID: "run-percent", WorkflowName: "Build-100%", State: "succeeded",
			CreatedAt: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)},
	} {
		if err := mem.CreateRun(run); err != nil {
			t.Fatal(err)
		}
		if err := sql.CreateRun(run); err != nil {
			t.Fatal(err)
		}
		act := state.Activation{ID: run.ID + "-act", NodeID: "summary", RunID: run.ID, State: "running"}
		if err := mem.CreateActivation(&act); err != nil {
			t.Fatal(err)
		}
		if err := sql.CreateActivation(&act); err != nil {
			t.Fatal(err)
		}
		path := "RÉSUMÉ.txt"
		if run.ID == "run-percent" {
			path = "report_100%.pdf"
		}
		out := map[string]any{
			"report": map[string]any{
				"digest": "sha256:" + strings.Repeat("a", 64),
				"mime":   "text/plain",
				"path":   path,
				"size":   float64(1),
			},
		}
		if err := mem.PersistActivationOutputs(act.ID, out); err != nil {
			t.Fatal(err)
		}
		if err := sql.PersistActivationOutputs(act.ID, out); err != nil {
			t.Fatal(err)
		}
	}

	mpage, mtotal, _, err := mem.ListRunPage(0, 10, "100%", "", "")
	if err != nil {
		t.Fatal(err)
	}
	spage, stotal, _, err := sql.ListRunPage(0, 10, "100%", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if mtotal != 1 || stotal != 1 || len(spage) != 1 || spage[0].ID != "run-percent" || mpage[0].ID != "run-percent" {
		t.Fatalf("literal percent runs memory=%v sqlite=%v totals=%d,%d", runIDs(mpage), runIDs(spage), mtotal, stotal)
	}
	mouts, err := mem.ListOutputPage("", 0, 10, "100%")
	if err != nil {
		t.Fatal(err)
	}
	souts, err := sql.ListOutputPage("", 0, 10, "100%")
	if err != nil {
		t.Fatal(err)
	}
	if len(mouts) != 1 || len(souts) != 1 || souts[0].RunID != "run-percent" || mouts[0].Path != "report_100%.pdf" {
		t.Fatalf("literal percent outputs memory=%v sqlite=%v", mouts, souts)
	}
}
