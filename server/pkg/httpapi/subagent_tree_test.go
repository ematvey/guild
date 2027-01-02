package httpapi

import (
	"fmt"
	"testing"
	"time"
)

func TestBoundSubagentTreeNodes(t *testing.T) {
	rootID := "root-thread"
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	strPtr := func(s string) *string { return &s }

	nodes := []wireSubagentNode{
		{ThreadID: rootID, ChatID: rootID, Status: strPtr("running"), Depth: 0},
	}

	// Add 2 active children (running, waiting_approval).
	for i, st := range []string{"running", "waiting_approval"} {
		tid := fmt.Sprintf("active-%d", i+1)
		rid := fmt.Sprintf("run-active-%d", i+1)
		nodes = append(nodes, wireSubagentNode{
			ThreadID:       tid,
			ChatID:         tid,
			ParentThreadID: &rootID,
			RunID:          &rid,
			Status:         strPtr(st),
			Depth:          1,
			CreatedAt:      strPtr(base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)),
		})
	}

	// Add 13 completed children, plus 1 active grandchild under the OLDEST completed child (done-01)
	// to verify ancestor preservation keeps tree links intact!
	for i := 1; i <= 13; i++ {
		tid := fmt.Sprintf("done-%02d", i)
		rid := fmt.Sprintf("run-done-%02d", i)
		ts := base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		nodes = append(nodes, wireSubagentNode{
			ThreadID:       tid,
			ChatID:         tid,
			ParentThreadID: &rootID,
			RunID:          &rid,
			Status:         strPtr("completed"),
			Depth:          1,
			CreatedAt:      &ts,
			FinishedAt:     &ts,
		})
	}
	oldestDone := "done-01"
	grandchildRun := "run-grandchild-active"
	nodes = append(nodes, wireSubagentNode{
		ThreadID:       "grandchild-active",
		ChatID:         "grandchild-active",
		ParentThreadID: &oldestDone,
		RunID:          &grandchildRun,
		Status:         strPtr("running"),
		Depth:          2,
		CreatedAt:      strPtr(base.Add(20 * time.Minute).Format(time.RFC3339)),
	})

	bounded := boundSubagentTreeNodes(nodes, rootID, 10)

	kept := map[string]wireSubagentNode{}
	for _, n := range bounded {
		kept[n.ThreadID] = n
	}

	root := kept[rootID]
	if root.TotalChildren == nil || *root.TotalChildren != 16 {
		t.Fatalf("expected total_children=16, got %v", root.TotalChildren)
	}
	// done-01 is retained as ancestor of grandchild-active; done-04..done-13 (10 latest) are kept;
	// done-02 and done-03 (2 older completed) are hidden!
	if root.HiddenCompletedCount == nil || *root.HiddenCompletedCount != 2 {
		t.Fatalf("expected hidden_completed_count=2, got %v", root.HiddenCompletedCount)
	}
	for _, mustKeep := range []string{rootID, "active-1", "active-2", "grandchild-active", "done-01", "done-13", "done-04"} {
		if _, ok := kept[mustKeep]; !ok {
			t.Fatalf("expected %q in bounded tree", mustKeep)
		}
	}
	for _, mustHide := range []string{"done-02", "done-03"} {
		if _, ok := kept[mustHide]; ok {
			t.Fatalf("expected older completed %q to be hidden", mustHide)
		}
	}
}
