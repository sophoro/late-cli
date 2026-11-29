package compaction

// Purge tests — the port of the reference test_store.py purge cases (only
// the right lifecycles go; no task id leaves task records alone) plus the
// file-backed tombstone replay.

import (
	"os"
	"strings"
	"testing"
)

func putLifecycle(s *Store, id, lifecycle string, turn int, taskID string) {
	s.PutRecord(Record{ID: id, Text: "x x x", Lifecycle: lifecycle, CreatedTurn: turn, TaskID: taskID})
}

func TestPurgeEvictsOnlyTheRightLifecycles(t *testing.T) {
	s := NewStore()
	putLifecycle(s, "r:turn-old", LifecycleTurn, 1, "")
	putLifecycle(s, "r:turn-new", LifecycleTurn, 9, "")
	putLifecycle(s, "r:task", LifecycleTask, 1, "t-1")
	putLifecycle(s, "r:other-task", LifecycleTask, 1, "t-2")
	putLifecycle(s, "r:session", LifecycleSession, 1, "")
	putLifecycle(s, "r:permanent", LifecyclePermanent, 1, "")

	if n := s.Purge(5, "t-1"); n != 2 {
		t.Fatalf("purged %d, want 2", n)
	}
	want := map[string]bool{"r:turn-new": true, "r:other-task": true, "r:session": true, "r:permanent": true}
	got := map[string]bool{}
	for _, r := range s.Records() {
		got[r.ID] = true
	}
	if len(got) != len(want) {
		for id := range want {
			if !got[id] {
				t.Errorf("missing survivor %s: %v", id, got)
			}
		}
		t.Errorf("records = %v, want %v", got, want)
	}
	if _, ok := s.GetRecord("r:turn-old"); ok {
		t.Error("old turn record survived")
	}
	// Idempotent: nothing new to evict, nothing appended.
	if n := s.Purge(5, "t-1"); n != 0 {
		t.Errorf("second purge = %d, want 0", n)
	}
	// Order keeps the survivors in their original sequence.
	if ids := s.Records(); ids[0].ID != "r:turn-new" || ids[len(ids)-1].ID != "r:permanent" {
		t.Errorf("order after purge = %v", []string{ids[0].ID, ids[len(ids)-1].ID})
	}
}

func TestPurgeWithoutATaskIDLeavesTaskRecordsAlone(t *testing.T) {
	s := NewStore()
	putLifecycle(s, "r:task", LifecycleTask, 1, "t-1")
	if n := s.Purge(99, ""); n != 0 {
		t.Errorf("purged %d, want 0 (task records need a named task to die)", n)
	}
}

func TestPurgeTombstoneSurvivesRestart(t *testing.T) {
	path := "/tmp/purge-test-store.jsonl"
	os.Remove(path)
	defer os.Remove(path)

	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	putLifecycle(s, "r:gone", LifecycleTurn, 1, "")
	putLifecycle(s, "r:keep", LifecycleSession, 1, "")
	if n := s.Purge(3, ""); n != 1 {
		t.Fatalf("purged %d, want 1", n)
	}

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.GetRecord("r:gone"); ok {
		t.Error("the tombstone did not replay: evicted record is back")
	}
	if _, ok := reopened.GetRecord("r:keep"); !ok {
		t.Error("the session record must survive the reload")
	}
	// A re-put AFTER the tombstone resurrects the id (later lines win).
	reopened.PutRecord(Record{ID: "r:gone", Text: "written again", Lifecycle: LifecycleSession})
	third, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := third.GetRecord("r:gone"); !ok {
		t.Error("a record re-written after the purge must survive the reload")
	}
	body, _ := os.ReadFile(path)
	if !strings.Contains(string(body), `"op":"purge"`) {
		t.Error("no purge tombstone on disk")
	}
}
