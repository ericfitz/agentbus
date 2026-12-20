package mcpserver

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/procs"
	"github.com/ericfitz/agentbus/internal/repoconfig"
)

// projectDirs remembers the project directory each registered identity was
// registered with, so a later subscribe or unsubscribe by that identity edits
// the right repository file even when the server started elsewhere.
type projectDirs struct {
	mu       sync.Mutex
	m        map[string]string
	keys     map[string]string   // session_key -> directory recorded at a register
	repoTags map[string][]string // top-level name -> repo tags read at its register
}

// setKey records the directory a register with sessionKey resolved, so a
// later register with the same key and no handoff or cwd reuses it (ADR 0035
// decision 11) instead of falling back to the startup directory.
func (p *projectDirs) setKey(sessionKey, dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keys == nil {
		p.keys = map[string]string{}
	}
	p.keys[sessionKey] = dir
}

func (p *projectDirs) getKey(sessionKey string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d, ok := p.keys[sessionKey]
	return d, ok
}

func (p *projectDirs) set(as, dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]string{}
	}
	p.m[as] = dir
}

// setTags records the repo tags read at a register; tags returns them for
// that exact name or, for a subagent (parent/name) registered in another
// process (ADR 0016), its parent's.
func (p *projectDirs) setTags(as string, tags []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.repoTags == nil {
		p.repoTags = map[string][]string{}
	}
	p.repoTags[as] = tags
}

func (p *projectDirs) tags(as string) []string {
	top, _, _ := strings.Cut(as, "/")
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.repoTags[as]; ok {
		return t
	}
	return p.repoTags[top]
}

func (p *projectDirs) get(as string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d, ok := p.m[as]
	return d, ok
}

// validDir checks that dir is an existing absolute directory.
func validDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return &bus.Error{Code: "validation", Message: "cwd must be an absolute path"}
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return &bus.Error{Code: "validation", Message: "cwd must be an existing directory"}
	}
	return nil
}

// locatePersistFile finds the repository file for a persistent subscribe or
// unsubscribe: the nearest .local/agentbus.json above dir. When there is none
// it returns a nil file and createAt, the nearest git root where one would be
// created (identity = that directory's basename); outside a git repository it
// fails. It never creates anything, so a caller can validate before it
// changes the bus or the file system.
func locatePersistFile(dir string) (f *repoconfig.File, createAt string, err error) {
	f, err = repoconfig.Find(dir)
	if err != nil || f != nil {
		return f, "", persistWrap(err)
	}
	for d := dir; ; d = filepath.Dir(d) {
		if _, serr := os.Stat(filepath.Join(d, ".git")); serr == nil {
			if nerr := bus.NameRule(filepath.Base(d)); nerr != nil {
				return nil, "", persistWrap(errors.New("repository directory name is not a valid identity: " + nerr.Error()))
			}
			return nil, d, nil
		}
		if filepath.Dir(d) == d || d == "" {
			return nil, "", persistWrap(errors.New("not inside a git repository; nothing to persist to"))
		}
	}
}

func persistWrap(err error) error {
	if err == nil {
		return nil
	}
	return persistErr(err)
}

// harnessComm names the executable of a harness process; a test seam.
var harnessComm = func(pid int) string {
	if pid <= 0 {
		return ""
	}
	c, err := procs.System.Comm(pid)
	if err != nil {
		return ""
	}
	return c
}

// noSourceSingleConversationCLI reports whether comm is the Antigravity CLI
// (agy), which holds one conversation per process and sends no SessionStart
// source, so a new key from the same process means /clear or /new. register
// applies it only when the hook handoff has no source: Desktop and IDE
// conversations are stored as startup (ADR 0036 amendment, issue #72).
func noSourceSingleConversationCLI(comm string) bool {
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(comm, `\`, "/")))
	base = strings.TrimSuffix(base, ".exe")
	return base == "agy"
}

// persistTarget is the repository file located before a bus change: f when
// one exists, else createAt, where one is created once the bus call succeeds.
type persistTarget struct {
	f        *repoconfig.File
	createAt string
}

func (t persistTarget) file() (*repoconfig.File, error) {
	if t.f != nil || t.createAt == "" {
		return t.f, nil
	}
	f, err := repoconfig.Create(t.createAt, filepath.Base(t.createAt))
	return f, persistWrap(err)
}
