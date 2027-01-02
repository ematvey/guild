package gitmemory

import (
	"slices"
	"testing"
)

func TestVersionedFiles(t *testing.T) {
	body := "contents"
	write := Request{Action: "publish", Path: "notes/plan.md", Content: &body}
	first, data, err := Apply(nil, "", "builder", write)
	if err != nil {
		t.Fatal(err)
	}
	other := write
	other.Path = "report.txt"
	second, data, err := Apply(data, first.Revision, "tester", other)
	if err != nil {
		t.Fatal(err)
	}
	write.Base = first.Blob
	body = "updated"
	third, data, err := Apply(data, second.Revision, "builder", write)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = Apply(data, third.Revision, "tester", write); err == nil {
		t.Fatal("accepted stale edit")
	}
	for rev, want := range map[string]string{first.Revision: "contents", "": "updated"} {
		got, _, err := Apply(data, third.Revision, "", Request{Action: "read", Revision: rev, Path: write.Path, IncludeHistory: true})
		if err != nil || len(got.History) != 2 || got.History[0].Revision != third.Revision || got.History[1].Revision != first.Revision || got.Content == nil || *got.Content != want {
			t.Fatalf("read %s: %+v %v", rev, got, err)
		}
	}
	list, _, err := Apply(data, third.Revision, "", Request{Action: "list"})
	if err != nil || !slices.Equal(list.Files, []string{"notes/plan.md", "report.txt"}) {
		t.Fatalf("list: %+v %v", list, err)
	}
	for _, p := range []string{"/absolute", "../escape", ".git/config", "nested/.Git/config", "a\\b", "."} {
		if _, _, err := Apply(nil, "", "", Request{Action: "publish", Path: p, Content: &body}); err == nil {
			t.Errorf("accepted %s", p)
		}
	}
}
