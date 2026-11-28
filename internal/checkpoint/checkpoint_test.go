package checkpoint

import (
	"errors"
	"testing"
)

// journal accepts what the real stores accept: the write that follows the
// stored revision, or a repeat of the stored revision with the same data.
type journal struct {
	revision int64
	data     string
	lose     int // writes that fail without being stored
	drop     int // writes that are stored and still answered with an error
}

func (j *journal) write(revision int64, data string) error {
	if revision != j.revision+1 && (revision != j.revision || data != j.data) {
		return errors.New("stale write refused")
	}
	if j.lose > 0 {
		j.lose--
		return errors.New("journal unavailable")
	}
	j.revision, j.data = revision, data
	if j.drop > 0 {
		j.drop--
		return errors.New("acknowledgement lost")
	}
	return nil
}

func TestRevisionAdvancesOnlyWithAStoredWrite(t *testing.T) {
	for name, j := range map[string]*journal{"refused before commit": {revision: 7, lose: 1}, "stored, acknowledgement lost": {revision: 7, drop: 1}} {
		t.Run(name, func(t *testing.T) {
			var s Sequence
			revision := int64(7)
			if err := s.Save(&revision, func() error { return j.write(revision, "applying") }); err == nil || revision != 7 {
				t.Fatalf("failed write counted as stored: revision %d, %v", revision, err)
			}
			// The interruption must land whichever of the two happened.
			if err := s.Save(&revision, func() error { return j.write(revision, "interrupted") }); err != nil {
				t.Fatal(err)
			}
			if revision != j.revision || j.data != "interrupted" {
				t.Fatalf("runner at revision %d, journal at %d with %q", revision, j.revision, j.data)
			}
			if err := s.Save(&revision, func() error { return j.write(revision, "resumed") }); err != nil || revision != j.revision || j.data != "resumed" {
				t.Fatalf("later checkpoint lost: runner %d, journal %d %q, %v", revision, j.revision, j.data, err)
			}
		})
	}
}

func TestRepeatedFailuresStillFindTheJournal(t *testing.T) {
	j := &journal{revision: 3, drop: 1, lose: 0}
	var s Sequence
	revision := int64(3)
	save := func(data string) error { return s.Save(&revision, func() error { return j.write(revision, data) }) }
	if save("a") == nil { // stored as 4, answer lost
		t.Fatal("expected failure")
	}
	j.lose = 1
	if save("b") == nil || revision != 3 { // 4 refused, 5 not stored
		t.Fatal("expected failure")
	}
	if err := save("c"); err != nil || revision != 5 || j.revision != 5 || j.data != "c" {
		t.Fatalf("runner %d, journal %d %q, %v", revision, j.revision, j.data, err)
	}
}

func TestAnotherOwnersJournalIsNeverWritten(t *testing.T) {
	var s Sequence
	revision, calls := int64(2), 0
	refuse := func() error { calls++; return errors.New("stale write refused") }
	if err := s.Save(&revision, refuse); err == nil || err.Error() != "stale write refused" || revision != 2 || calls != 1 {
		t.Fatalf("revision %d after %d writes: %v", revision, calls, err)
	}
	if err := s.Save(&revision, refuse); err == nil || revision != 2 || calls != 3 {
		t.Fatalf("revision %d after %d writes: %v", revision, calls, err)
	}
}
