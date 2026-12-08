package prune

import "testing"

func TestOutsideRefsAgentDataEntries(t *testing.T) {
	got := outsideRefs("ссылка agent-data/ticket/akit/issue-one/brief.md и `agent-data/month/demo/report-0101/`.")
	want := map[string]bool{
		"agent-data:ticket/akit/issue-one":  true,
		"agent-data:month/demo/report-0101": true,
	}
	for _, id := range got {
		if !want[id] {
			t.Errorf("unexpected reference %q", id)
		}
		delete(want, id)
	}
	for id := range want {
		t.Errorf("missing reference %q", id)
	}
	if got := outsideRefs("claude-tmp/entry and agent-data/ticket/akit/issue-two/file"); len(got) != 2 || got[0] != "entry" || got[1] != "agent-data:ticket/akit/issue-two" {
		t.Fatalf("claude-tmp or agent-data refs changed: %#v", got)
	}
}
