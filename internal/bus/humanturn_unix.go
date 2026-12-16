//go:build !windows

package bus

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// takeSeq makes each take's claim name unique within this process.
var takeSeq atomic.Uint64

// claimMarker claims path for exactly one of any overlapping callers, in this
// process or another, and removes it. The claim is a rename to a name unique
// to the caller, not a bare os.Remove: on APFS several overlapping unlinks of
// one path can all report success, while exactly one rename of it does. The
// claimed file is then statted for its mtime and removed.
func claimMarker(path string) (mtime time.Time, haveMtime, ok bool) {
	claimed := fmt.Sprintf("%s.take-%d-%d", path, os.Getpid(), takeSeq.Add(1))
	if os.Rename(path, claimed) != nil {
		return time.Time{}, false, false
	}
	if fi, err := os.Stat(claimed); err == nil {
		mtime, haveMtime = fi.ModTime(), true
	}
	_ = os.Remove(claimed)
	return mtime, haveMtime, true
}
