package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dashpay/dash-network-go/internal/managed"
	"github.com/dashpay/dash-network-go/internal/spec"
)

type releaser struct {
	err   error
	owner string
}

func (r *releaser) Release(_ context.Context, _ managed.Fleet, owner string) error {
	r.owner = owner
	return r.err
}

// managed-unlock accepted --out and wrote nothing. It now reports the released
// claim like the other commands, and reports nothing when no claim was released.
func TestManagedUnlockReportsTheReleasedClaim(t *testing.T) {
	f := managed.Fleet{Metadata: spec.Metadata{Name: "devnet-example"}}
	for _, c := range []struct {
		name    string
		toFile  bool
		release error
	}{
		{"standard output", false, nil},
		{"out file", true, nil},
		{"refused, standard output", false, errors.New("claim changed; no unlock performed")},
		{"refused, out file", true, errors.New("claim changed; no unlock performed")},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			path := ""
			if c.toFile {
				path = filepath.Join(t.TempDir(), "unlock.json")
			}
			store := &releaser{err: c.release}
			err := unlock(context.Background(), store, f, "runner-1", &out, path)
			if (err != nil) != (c.release != nil) || store.owner != "runner-1" {
				t.Fatalf("release error %v, got %v for owner %q", c.release, err, store.owner)
			}
			written := out.Bytes()
			if c.toFile {
				if out.Len() != 0 {
					t.Fatal("wrote to standard output as well as --out")
				}
				written, _ = os.ReadFile(path)
			}
			if c.release != nil {
				if len(written) != 0 {
					t.Fatalf("reported a release that did not happen: %s", written)
				}
				return
			}
			var got struct{ Network, ReleasedOwner string }
			if e := json.Unmarshal(written, &got); e != nil || got.Network != "devnet-example" || got.ReleasedOwner != "runner-1" {
				t.Fatalf("unexpected report %q: %v", written, e)
			}
		})
	}
}

func TestManagedCommandsRequireExplicitScopeBeforeAWS(t *testing.T) {
	for _, command := range []string{"managed-import", "managed-enroll", "managed-plan", "managed-deploy", "managed-upgrade", "managed-doctor", "managed-operation", "managed-unlock"} {
		t.Run(command, func(t *testing.T) {
			var out, errout bytes.Buffer
			if e := Run(context.Background(), []string{command}, &out, &errout, "test"); e == nil {
				t.Fatal("accepted implicit intent")
			}
			if e := Run(context.Background(), []string{command, "--help"}, &out, &errout, "test"); e != nil {
				t.Fatal(e)
			}
			if !strings.Contains(errout.String(), "Usage") {
				t.Fatal("no emergency help")
			}
		})
	}
}
