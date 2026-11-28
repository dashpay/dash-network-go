package managed

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// faultyStore fails one chosen write, either refusing it or storing it and
// losing the answer. The plain memory store never fails before it commits.
type faultyStore struct {
	*memory
	fail   func(Record) bool
	stored bool
}

func (s *faultyStore) Save(ctx context.Context, f Fleet, r Record, o string) error {
	if s.fail != nil && s.fail(r) {
		s.fail = nil
		if s.stored {
			if err := s.memory.Save(ctx, f, r, o); err != nil {
				return err
			}
		}
		return errors.New("journal unavailable")
	}
	return s.memory.Save(ctx, f, r, o)
}

// A checkpoint that fails must not cost the interruption record: the runner
// may not count a revision the journal never stored.
func TestFailedCheckpointStillRecordsTheManagedInterruption(t *testing.T) {
	for _, stored := range []bool{false, true} {
		s, r, m, b := setup(t)
		enroll(t, s, r)
		p, e := Build(s, "upgrade", "tenderdash", "", pins(s, "tenderdash", "b"), time.Now())
		if e != nil {
			t.Fatal(e)
		}
		r.Store = &faultyStore{memory: m, stored: stored, fail: func(r Record) bool { return r.Phase == "applying" }}
		ctx, c := deadline()
		_, e = r.Execute(ctx, p)
		c()
		if e == nil || !strings.Contains(e.Error(), "journal unavailable") {
			t.Fatal("expected the checkpoint failure", e)
		}
		for _, q := range b.calls {
			if q.Action == "apply" {
				t.Fatal("applied past a failed checkpoint")
			}
		}
		if m.r.Phase != "interrupted" || !strings.Contains(m.r.LastError, "journal unavailable") || m.owner != "" {
			t.Fatalf("interruption lost (stored=%v): phase %q, error %q", stored, m.r.Phase, m.r.LastError)
		}
		ctx, c = deadline()
		result, e := r.Execute(ctx, p)
		c()
		if e != nil || result.Phase != "complete" {
			t.Fatal("resume after a failed checkpoint", e)
		}
	}
}
