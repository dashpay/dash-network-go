// Package checkpoint advances a journal revision only when the write that
// carries it is known to be stored.
//
// Every journal write is conditional on the revision before it. A runner that
// counted a failed write would hold a revision the journal never reached, and
// every later write, the one that records the interruption included, would be
// refused as stale.
package checkpoint

import "errors"

// Sequence remembers how many writes ended in an error. A write that returned
// an error may still have been stored (its acknowledgement was lost), so after
// one the journal holds either the last confirmed revision or one of the
// unconfirmed ones. Only the claim's owner writes, so nothing else can be there.
type Sequence struct{ unconfirmed int64 }

// Save calls write with *revision set to the revision after the last confirmed
// one and, while earlier writes are unconfirmed, to each revision one of them
// may have reached. The journal accepts exactly the write that follows what it
// holds. On success *revision is the stored revision; on failure it is left at
// the last confirmed one.
func (s *Sequence) Save(revision *int64, write func() error) error {
	confirmed := *revision
	var failed []error
	for *revision = confirmed + 1; *revision <= confirmed+1+s.unconfirmed; *revision++ {
		err := write()
		if err == nil {
			s.unconfirmed = 0
			return nil
		}
		if len(failed) == 0 || failed[len(failed)-1].Error() != err.Error() {
			failed = append(failed, err)
		}
	}
	*revision = confirmed
	s.unconfirmed++
	if len(failed) == 1 {
		return failed[0]
	}
	return errors.Join(failed...)
}
