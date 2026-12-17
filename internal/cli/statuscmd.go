package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
)

// SetStatusCmd is `agentbus set-status` (issue #43): it records a status for
// the session this process runs for, or for as when given. The session must
// be live.
func SetStatusCmd(cfg config.Config, as, cwd, tag, text, problem string, out, warn io.Writer) error {
	h, herr := harnessUnlessNamed(as)
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	name, err := parkIdentity(b, as, h, herr, cwd, warn)
	if err != nil {
		return err
	}
	if name == "" {
		return ErrNoIdentity
	}
	st, err := b.SetStatusFor(name, tag, text, problem)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "status for %s: revision %d\n", name, st.Revision)
	return err
}

// StatusSortModes are the values of `statuses -sort`.
var StatusSortModes = []string{"time", "name", "tag"}

// tagLabel is the tag as the table shows it: — for a never-set status, which
// sorts after every ASCII tag.
func tagLabel(e bus.BoardEntry) string {
	if e.Tag == "" {
		return "—"
	}
	return e.Tag
}

// SortBoard orders e in place by "time" (newest first; never-set entries,
// SetAt 0, last), "name", or "tag" (alphabetical by the displayed tag). Ties
// break by name. Any other by is an error.
func SortBoard(e []bus.BoardEntry, by string) error {
	var less func(a, b bus.BoardEntry) (lt, eq bool)
	switch by {
	case "time":
		less = func(a, b bus.BoardEntry) (bool, bool) { return a.SetAt > b.SetAt, a.SetAt == b.SetAt }
	case "name":
		less = func(a, b bus.BoardEntry) (bool, bool) { return false, true }
	case "tag":
		less = func(a, b bus.BoardEntry) (bool, bool) { return tagLabel(a) < tagLabel(b), tagLabel(a) == tagLabel(b) }
	default:
		return fmt.Errorf("unknown sort %q; use one of %s", by, strings.Join(StatusSortModes, ", "))
	}
	sort.SliceStable(e, func(i, j int) bool {
		if lt, eq := less(e[i], e[j]); !eq {
			return lt
		}
		return e[i].Identity < e[j].Identity
	})
	return nil
}

// Statuses is `agentbus statuses`: the board (live sessions plus recently
// offline ones) as a table or JSON, or with a name that name's status
// history, oldest first.
func Statuses(cfg config.Config, name, sortBy string, asJSON bool, out io.Writer) error {
	if sortBy == "" {
		sortBy = "time"
	}
	if err := SortBoard(nil, sortBy); err != nil {
		return err
	}
	b, err := bus.Open(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	now := b.Now()
	if name != "" {
		hist, _, err := b.StatusHistory(name)
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(out).Encode(hist)
		}
		return writeStatusHistory(out, hist)
	}
	board, err := b.Board()
	if err != nil {
		return err
	}
	if err := SortBoard(board, sortBy); err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(out).Encode(board)
	}
	return writeStatusTable(out, board, now)
}

// writeStatusHistory prints h, oldest first, as columns revision, local
// time set, tag, text, problem. The time carries the date because a kept
// history can span days.
func writeStatusHistory(out io.Writer, h []bus.AgentStatus) error {
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "REV\tTIME\tTAG\tTEXT\tPROBLEM")
	for _, s := range h {
		at := time.UnixMilli(s.SetAt).Local().Format("2006-01-02 15:04:05")
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", s.Revision, at, s.Tag, s.Text, s.Problem)
	}
	return tw.Flush()
}

// writeStatusTable prints e as columns tag, name, age, text, problem.
func writeStatusTable(out io.Writer, e []bus.BoardEntry, now time.Time) error {
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "TAG\tNAME\tAGE\tTEXT\tPROBLEM")
	for _, x := range e {
		tag, age := tagLabel(x), "-"
		if x.SetAt > 0 {
			age = bus.ShortAge(now.Sub(time.UnixMilli(x.SetAt)))
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", tag, x.Identity, age, x.Text, x.Problem)
	}
	return tw.Flush()
}
