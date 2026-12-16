//go:build windows

package bus

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

// claimRetries and claimRetryWait bound the retries of an open that failed
// with a sharing violation. Another taker's handle makes a retry find the
// file gone; a brief foreign handle (an antivirus scan of a new marker) is
// waited out instead of failing every taker.
const (
	claimRetries   = 3
	claimRetryWait = 5 * time.Millisecond
)

// claimMarker claims path for exactly one of any overlapping callers, in this
// process or another, and removes it (#96). A rename does not do that here:
// Windows CI saw several of eight overlapping os.Rename calls on one path all
// succeed. Instead the caller opens the file with no sharing and
// FILE_FLAG_DELETE_ON_CLOSE: while it holds the handle every other open fails
// with a sharing violation, and closing the handle deletes the file, so a
// later open finds nothing. FILE_FLAG_OPEN_REPARSE_POINT makes a link at the
// path the thing deleted, never its target, as the Unix rename does. The
// mtime comes from the same handle. A note or Reset that overlaps the claim
// can fail on the sharing violation; the only caller, the Codex wake bridge,
// never runs on Windows (ADR 0039).
func claimMarker(path string) (mtime time.Time, haveMtime, ok bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return time.Time{}, false, false
	}
	var h windows.Handle
	for i := 0; ; i++ {
		h, err = windows.CreateFile(p, windows.DELETE|windows.FILE_READ_ATTRIBUTES, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_DELETE_ON_CLOSE|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || i == claimRetries {
			return time.Time{}, false, false
		}
		time.Sleep(claimRetryWait)
	}
	var fi windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &fi) == nil {
		mtime, haveMtime = time.Unix(0, fi.LastWriteTime.Nanoseconds()), true
	}
	if windows.CloseHandle(h) != nil {
		// The delete happens on the last close of the handle; a failed close
		// leaves it unknown, so the take does not count as a claim.
		return time.Time{}, false, false
	}
	return mtime, haveMtime, true
}
