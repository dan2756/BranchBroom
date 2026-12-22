package main

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Branch is one branch together with what we learned about it.
type Branch struct {
	Name     string // short name, e.g. feature/login
	Ref      string // full ref, e.g. refs/heads/feature/login
	Commit   string
	Date     time.Time // committer date of the tip
	Author   string
	Email    string
	Current  bool   // checked out in this worktree
	Worktree string // path of the worktree that has it checked out, if any
	Merged   bool   // tip is an ancestor of the base
	Squashed bool   // not merged, but its changes are on the base (--squash)
	Ahead    int    // commits on the branch that are not on the base
	Behind   int    // commits on the base that are not on the branch

	Protected string // why the branch is protected, or ""
}

// repo wraps the git queries the tool needs.
type repo struct {
	git    *gitRunner
	remote string
}

// detectBase picks the base branch name: the target of <remote>/HEAD,
// else main, else master.
func (r *repo) detectBase() (string, error) {
	head := "refs/remotes/" + r.remote + "/HEAD"
	if out, err := r.git.output("symbolic-ref", "--quiet", head); err == nil {
		// <remote>/HEAD is left dangling when the remote renames its
		// default branch, e.g. master to main; fall back then.
		target := strings.TrimSpace(out)
		if name, ok := strings.CutPrefix(target, "refs/remotes/"+r.remote+"/"); ok && name != "" && r.git.refExists(target) {
			return name, nil
		}
	}
	for _, name := range []string{"main", "master"} {
		if r.git.refExists("refs/heads/"+name) || r.git.refExists("refs/remotes/"+r.remote+"/"+name) {
			return name, nil
		}
	}
	return "", errors.New("cannot detect the base branch (no " + r.remote + "/HEAD, main or master); use --base")
}

// resolveBase turns a base branch name into a ref to compare against,
// preferring the local branch (the remote-tracking one with remoteMode),
// then the other one, then whatever git makes of the name. HEAD and
// revisions relative to it, such as HEAD~2, are taken as they are, so
// that they do not resolve to <remote>/HEAD.
//
// A remote-tracking shorthand such as origin/main is that ref, not a
// local branch that happens to share the name. Prepending refs/heads/
// or refs/remotes/<remote>/ to the whole shorthand would look up
// refs/heads/origin/main and refs/remotes/origin/origin/main instead.
func (r *repo) resolveBase(name string, remoteMode bool) (string, error) {
	local, tracking := "refs/heads/"+name, "refs/remotes/"+r.remote+"/"+name
	candidates := []string{local, tracking, name}
	if remoteMode {
		candidates = []string{tracking, local, name}
	}
	if isHeadRevision(name) {
		candidates = []string{name}
	} else if rest, ok := strings.CutPrefix(name, r.remote+"/"); ok && rest != "" {
		candidates = []string{"refs/remotes/" + r.remote + "/" + rest, local, name}
	}
	for _, ref := range candidates {
		if r.git.refExists(ref) {
			return ref, nil
		}
	}
	return "", fmt.Errorf("base branch %q not found", name)
}

// isHeadRevision reports whether name is HEAD or a revision relative to
// it, such as HEAD~2 or HEAD^.
func isHeadRevision(name string) bool {
	if i := strings.IndexAny(name, "~^@"); i >= 0 {
		name = name[:i]
	}
	return name == "HEAD"
}

// shortRef strips refs/heads/ or refs/remotes/ from a ref for display.
func shortRef(ref string) string {
	for _, p := range []string{"refs/heads/", "refs/remotes/"} {
		if s, ok := strings.CutPrefix(ref, p); ok {
			return s
		}
	}
	return ref
}

// plainBaseName is the branch to protect for a resolved base ref.
// A symbolic ref is followed one step, so --base origin/HEAD protects the
// branch it points at (trunk, main, ...) instead of a branch named HEAD.
// Revisions such as HEAD~1 have no symbolic name and stay as given, and a
// detached HEAD stays HEAD.
//
// Only a remote-tracking ref loses its <remote>/ prefix. A local branch
// named origin/feature is not the remote-tracking branch origin/feature,
// and stripping it would protect feature while leaving the base itself
// unprotected.
func (r *repo) plainBaseName(ref string) string {
	if out, err := r.git.output("rev-parse", "--symbolic-full-name", ref); err == nil {
		if full := strings.TrimSpace(out); full != "" && full != ref && full != "HEAD" {
			ref = full
		}
	}
	if name, ok := strings.CutPrefix(ref, "refs/remotes/"+r.remote+"/"); ok && name != "" {
		return name
	}
	return shortRef(ref)
}

// checkRemote fails unless r.remote is a configured remote.
func (r *repo) checkRemote() error {
	out, err := r.git.output("remote")
	if err != nil {
		return err
	}
	for _, name := range strings.Fields(out) {
		if name == r.remote {
			return nil
		}
	}
	return fmt.Errorf("no such remote %q", r.remote)
}

// remoteCurrent returns the branch names on r.remote that belong to the
// checked-out branch: the same name, and its upstream if that lives on
// r.remote. It is empty on a detached HEAD.
func (r *repo) remoteCurrent() (map[string]bool, error) {
	out, err := r.git.output("symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return nil, nil
	}
	head := strings.TrimSpace(out)
	names := map[string]bool{strings.TrimPrefix(head, "refs/heads/"): true}
	up, err := r.git.output("for-each-ref", "--format=%(upstream)", head)
	if err != nil {
		return nil, err
	}
	if name, ok := strings.CutPrefix(strings.TrimSpace(up), "refs/remotes/"+r.remote+"/"); ok && name != "" {
		names[name] = true
	}
	return names, nil
}

// remoteBranches keeps the remote-tracking refs that the fetch refspecs
// of r.remote map from the remote's branch of the same name, which is what
// git push <remote> --delete <name> deletes. Refs that a refspec maps from
// anything else, such as pull requests fetched with
// +refs/pull/*/head:refs/remotes/origin/pr/*, are not the remote's
// branches, even though +refs/heads/*:refs/remotes/origin/* matches them too.
//
// A pull-request refspec also matches a real branch whose name shares that
// prefix, such as pr/login. GitHub and GitLab number those requests, so a
// mapping from refs/pull/login/head does not hide the branch. A numeric
// mapping such as refs/pull/7/head still does.
func (r *repo) remoteBranches(branches []Branch) ([]Branch, error) {
	specs, err := r.git.configValues("remote." + r.remote + ".fetch")
	if err != nil {
		return nil, err
	}
	var kept []Branch
	for _, b := range branches {
		if remoteBranch(specs, b) {
			kept = append(kept, b)
		}
	}
	return kept, nil
}

// remoteBranch reports whether specs map b from the remote branch of the
// same name, and no other mapping claims the same tracking ref.
func remoteBranch(specs []string, b Branch) bool {
	fromBranch, fromOther := false, false
	for _, spec := range specs {
		src, ok := fetchSource(spec, b.Ref)
		if !ok {
			continue
		}
		if src == "refs/heads/"+b.Name {
			fromBranch = true
			continue
		}
		if id, ok := changeRequestID(src); ok && !decimalID(id) {
			continue
		}
		fromOther = true
	}
	return fromBranch && !fromOther
}

// changeRequestID returns the pull-request or merge-request number (or
// other id) in a ref such as refs/pull/7/head.
func changeRequestID(src string) (string, bool) {
	for _, prefix := range []string{"refs/pull/", "refs/merge-requests/"} {
		rest, ok := strings.CutPrefix(src, prefix)
		if !ok {
			continue
		}
		id, kind, ok := strings.Cut(rest, "/")
		if !ok || id == "" || (kind != "head" && kind != "merge") {
			return "", false
		}
		return id, true
	}
	return "", false
}

func decimalID(id string) bool {
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return id != ""
}

// fetchSource returns the remote ref that the fetch refspec spec, e.g.
// +refs/heads/*:refs/remotes/origin/*, stores in the local ref dst.
func fetchSource(spec, dst string) (string, bool) {
	src, pattern, ok := strings.Cut(strings.TrimPrefix(spec, "+"), ":")
	if !ok || strings.HasPrefix(src, "^") {
		return "", false
	}
	prefix, suffix, glob := strings.Cut(pattern, "*")
	if !glob {
		return src, pattern == dst
	}
	if len(dst) < len(prefix)+len(suffix) || !strings.HasPrefix(dst, prefix) || !strings.HasSuffix(dst, suffix) {
		return "", false
	}
	return strings.Replace(src, "*", dst[len(prefix):len(dst)-len(suffix)], 1), true
}

const refFormat = "%(refname)%00%(objectname)%00%(committerdate:unix)%00%(authorname)%00%(authoremail)%00%(HEAD)%00%(symref)%00%(worktreepath)"

// parsePythonRecords reads for-each-ref --python output. Each atom is a
// single-quoted Python string; records are separated by newlines and the
// fields of a record by NULs (the %00 in refFormat). Newlines inside a
// field are the two characters \ and n, so they do not split the record.
func parsePythonRecords(out string, n int) ([][]string, error) {
	var recs [][]string
	i := 0
	for i < len(out) {
		if out[i] == '\n' {
			i++
			continue
		}
		fields := make([]string, 0, n)
		for len(fields) < n {
			val, next, err := unquotePython(out, i)
			if err != nil {
				return nil, err
			}
			fields = append(fields, val)
			i = next
			if len(fields) == n {
				break
			}
			if i >= len(out) || out[i] != 0 {
				return nil, fmt.Errorf("unexpected for-each-ref output: %q", quoteRest(out, i))
			}
			i++
		}
		recs = append(recs, fields)
	}
	return recs, nil
}

// unquotePython decodes one Python string starting at s[i], which must be
// a single quote. Git escapes \, ' and newline; everything else is literal.
func unquotePython(s string, i int) (string, int, error) {
	if i >= len(s) || s[i] != '\'' {
		return "", 0, fmt.Errorf("unexpected for-each-ref output: %q", quoteRest(s, i))
	}
	i++
	var b strings.Builder
	for i < len(s) {
		c := s[i]
		if c == '\\' {
			if i+1 >= len(s) {
				return "", 0, errors.New("truncated escape in for-each-ref output")
			}
			switch s[i+1] {
			case '\\', '\'':
				b.WriteByte(s[i+1])
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			default:
				return "", 0, fmt.Errorf("unknown escape \\%c in for-each-ref output", s[i+1])
			}
			i += 2
			continue
		}
		if c == '\'' {
			return b.String(), i + 1, nil
		}
		b.WriteByte(c)
		i++
	}
	return "", 0, errors.New("unterminated quote in for-each-ref output")
}

func quoteRest(s string, i int) string {
	if i > len(s) {
		i = len(s)
	}
	rest := s[i:]
	if len(rest) > 60 {
		rest = rest[:60]
	}
	return rest
}

// listRefs reads branch tips under prefix (e.g. refs/heads/), skipping
// symbolic refs such as refs/remotes/origin/HEAD.
//
// --python quotes every atom. A worktree path may contain a newline, a
// quote, or a backslash; splitting the raw output on newlines would then
// reject the whole repository.
func (r *repo) listRefs(prefix string) ([]Branch, error) {
	out, err := r.git.output("for-each-ref", "--python", "--format="+refFormat, prefix)
	if err != nil {
		return nil, err
	}
	records, err := parsePythonRecords(out, 8)
	if err != nil {
		return nil, err
	}
	var branches []Branch
	for _, f := range records {
		if f[6] != "" {
			continue
		}
		unix, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bad commit date for %s: %v", f[0], err)
		}
		branches = append(branches, Branch{
			Name:     strings.TrimPrefix(f[0], prefix),
			Ref:      f[0],
			Commit:   f[1],
			Date:     time.Unix(unix, 0),
			Author:   f[3],
			Email:    strings.Trim(f[4], "<>"),
			Current:  f[5] == "*",
			Worktree: f[7],
		})
	}
	sort.SliceStable(branches, func(i, j int) bool {
		if !branches[i].Date.Equal(branches[j].Date) {
			return branches[i].Date.Before(branches[j].Date)
		}
		return branches[i].Name < branches[j].Name
	})
	return branches, nil
}

// landed reports whether the branch's work is on the base, by a real
// merge or (with --squash) a squash or rebase merge.
func (b Branch) landed() bool { return b.Merged || b.Squashed }

// classify fills in merge status and ahead/behind counts for each branch
// relative to base. With squash it also looks for squash-merged branches.
func (r *repo) classify(branches []Branch, base string, squash bool) error {
	for i := range branches {
		b := &branches[i]
		merged, err := r.git.check("merge-base", "--is-ancestor", b.Ref, base)
		if err != nil {
			return err
		}
		b.Merged = merged
		if b.Behind, b.Ahead, err = r.aheadBehind(base, b.Ref); err != nil {
			return err
		}
		if squash && !merged {
			if b.Squashed, err = r.squashMerged(base, b.Ref); err != nil {
				return err
			}
		}
	}
	return nil
}

// aheadBehind counts commits only on base (left) and only on ref (right).
func (r *repo) aheadBehind(base, ref string) (left, right int, err error) {
	out, err := r.git.output("rev-list", "--left-right", "--count", base+"..."+ref)
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("unexpected rev-list output: %q", out)
	}
	if left, err = strconv.Atoi(f[0]); err != nil {
		return 0, 0, err
	}
	if right, err = strconv.Atoi(f[1]); err != nil {
		return 0, 0, err
	}
	return left, right, nil
}
