package gitmemory

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

type Request struct {
	IncludeHistory               bool
	Action, Path, Revision, Base string
	Content                      *string
}
type FileRevision struct {
	Revision string    `json:"revision"`
	Author   string    `json:"author"`
	Time     time.Time `json:"time"`
}
type Result struct {
	History  []FileRevision `json:"history,omitempty"`
	Revision string         `json:"revision"`
	Files    []string       `json:"files,omitempty"`
	Content  *string        `json:"content,omitempty"`
	Blob     string         `json:"blob,omitempty"`
	Author   string         `json:"revision_author,omitempty"`
}

func validPath(p string) bool {
	if !fs.ValidPath(p) || p == "." || strings.ContainsAny(p, "\\\x00\r\n") || !utf8.ValidString(p) {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

// Apply reads a committed tree or publishes a single file on main. A caller
// supplies the blob it read, so concurrent writes to unrelated files compose.
func Apply(data []byte, head, author string, req Request) (Result, []byte, error) {
	var result Result
	if req.Action != "list" && req.Action != "read" && req.Action != "publish" {
		return result, nil, errors.New("expected list, read or publish")
	}
	if req.Action != "list" && !validPath(req.Path) {
		return result, nil, errors.New("expected a relative file path")
	}
	if req.Action == "publish" && (req.Content == nil || req.Revision != "" || !utf8.ValidString(*req.Content) || strings.ContainsRune(*req.Content, 0)) {
		return result, nil, errors.New("publish requires text content and targets the latest revision")
	}
	bare := memfs.New()
	var err error
	if head != "" {
		bare, err = unpackBareFS(data)
		if err != nil {
			return result, nil, err
		}
	}
	storage := filesystem.NewStorage(bare, cache.NewObjectLRUDefault())
	var repo *git.Repository
	if head == "" {
		repo, err = git.InitWithOptions(storage, memfs.New(), git.InitOptions{DefaultBranch: plumbing.Main})
	} else {
		repo, err = git.Open(storage, memfs.New())
	}
	if err != nil {
		return result, nil, err
	}
	revision := head
	if req.Revision != "" {
		revision = req.Revision
	}
	result.Revision = revision
	if revision != "" {
		if !plumbing.IsHash(revision) {
			return result, nil, errors.New("invalid commit ID")
		}
		commit, err := repo.CommitObject(plumbing.NewHash(revision))
		if err != nil {
			return result, nil, errors.New("unknown revision in this swarm")
		}
		result.Author = commit.Author.Name
		tree, err := commit.Tree()
		if err != nil {
			return result, nil, err
		}
		if req.Action == "list" {
			err = tree.Files().ForEach(func(f *object.File) error { result.Files = append(result.Files, f.Name); return nil })
			return result, nil, err
		}
		file, err := tree.File(req.Path)
		if err == nil {
			result.Blob = file.Hash.String()
			if req.Action == "read" {
				body, err := file.Contents()
				result.Content = &body
				if err == nil && req.IncludeHistory {
					log, e := repo.Log(&git.LogOptions{From: plumbing.NewHash(head), PathFilter: func(name string) bool { return name == req.Path }})
					if e != nil {
						return result, nil, e
					}
					err = log.ForEach(func(c *object.Commit) error {
						result.History = append(result.History, FileRevision{Revision: c.Hash.String(), Author: c.Author.Name, Time: c.Author.When})
						return nil
					})
				}
				return result, nil, err
			}
		} else if !errors.Is(err, object.ErrFileNotFound) {
			return result, nil, err
		}
	}
	if req.Action == "list" {
		return result, nil, nil
	}
	if req.Action == "read" {
		return result, nil, errors.New("file not found")
	}
	if result.Blob != req.Base {
		return result, nil, errors.New("file changed since your read; read the latest file and reconcile before publishing")
	}
	wt, err := repo.Worktree()
	if err != nil {
		return result, nil, err
	}
	if head != "" {
		if err = wt.Checkout(&git.CheckoutOptions{Branch: plumbing.Main, Force: true}); err != nil {
			return result, nil, err
		}
	}
	dir := path.Dir(req.Path)
	if dir != "." {
		if err = wt.Filesystem.MkdirAll(dir, 0755); err != nil {
			return result, nil, err
		}
	}
	f, err := wt.Filesystem.OpenFile(req.Path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return result, nil, err
	}
	_, err = io.WriteString(f, *req.Content)
	closeErr := f.Close()
	if err != nil {
		return result, nil, err
	}
	if closeErr != nil {
		return result, nil, closeErr
	}
	blob, err := wt.Add(req.Path)
	if err != nil {
		return result, nil, err
	}
	if result.Blob == blob.String() {
		return result, nil, nil
	}
	id, err := wt.Commit(fmt.Sprintf("Publish %s", req.Path), &git.CommitOptions{Author: &object.Signature{Name: author, Email: "swarm@guild.example.com", When: time.Now().UTC()}})
	if err != nil {
		return result, nil, err
	}
	archive, err := packBareFS(bare, maxBundleBytes)
	return Result{Revision: id.String(), Blob: blob.String(), Author: author}, archive, err
}

// CommitBatch atomically applies a batch of text file upserts and deletes on
// main and returns the new commit revision and compressed bare repository
// archive (or a nil archive when the working tree is unchanged).
func CommitBatch(data []byte, head, author, message string, upserts map[string]string, deletes []string) (Result, []byte, error) {
	var result Result
	if len(upserts) == 0 && len(deletes) == 0 {
		return Result{Revision: head}, nil, nil
	}
	upsertPaths := make([]string, 0, len(upserts))
	for p, content := range upserts {
		if !validPath(p) {
			return result, nil, fmt.Errorf("expected a relative file path: %q", p)
		}
		if !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
			return result, nil, fmt.Errorf("memory content must be valid UTF-8 text: %q", p)
		}
		upsertPaths = append(upsertPaths, p)
	}
	sort.Strings(upsertPaths)
	deletePaths := make([]string, 0, len(deletes))
	for _, p := range deletes {
		if !validPath(p) {
			return result, nil, fmt.Errorf("expected a relative file path: %q", p)
		}
		deletePaths = append(deletePaths, p)
	}
	sort.Strings(deletePaths)

	bare := memfs.New()
	var err error
	if head != "" {
		bare, err = unpackBareFS(data)
		if err != nil {
			return result, nil, err
		}
	}
	storage := filesystem.NewStorage(bare, cache.NewObjectLRUDefault())
	var repo *git.Repository
	if head == "" {
		repo, err = git.InitWithOptions(storage, memfs.New(), git.InitOptions{DefaultBranch: plumbing.Main})
	} else {
		repo, err = git.Open(storage, memfs.New())
	}
	if err != nil {
		return result, nil, err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return result, nil, err
	}
	if head != "" {
		if err = wt.Checkout(&git.CheckoutOptions{Branch: plumbing.Main, Force: true}); err != nil {
			return result, nil, err
		}
	}

	for _, p := range deletePaths {
		if _, statErr := wt.Filesystem.Stat(p); statErr == nil {
			if _, err = wt.Remove(p); err != nil {
				return result, nil, err
			}
		}
	}
	for _, p := range upsertPaths {
		dir := path.Dir(p)
		if dir != "." {
			if err = wt.Filesystem.MkdirAll(dir, 0o755); err != nil {
				return result, nil, err
			}
		}
		f, err := wt.Filesystem.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return result, nil, err
		}
		_, writeErr := io.WriteString(f, upserts[p])
		closeErr := f.Close()
		if writeErr != nil {
			return result, nil, writeErr
		}
		if closeErr != nil {
			return result, nil, closeErr
		}
		if _, err = wt.Add(p); err != nil {
			return result, nil, err
		}
	}

	status, err := wt.Status()
	if err != nil {
		return result, nil, err
	}
	if status.IsClean() {
		return Result{Revision: head, Author: author}, nil, nil
	}
	if strings.TrimSpace(author) == "" {
		author = "guild"
	}
	if strings.TrimSpace(message) == "" {
		message = "Update memory"
	}
	id, err := wt.Commit(message, &git.CommitOptions{
		Author: &object.Signature{
			Name:  author,
			Email: "memory@guild.example.com",
			When:  time.Now().UTC(),
		},
	})
	if err != nil {
		return result, nil, err
	}
	archive, err := packBareFS(bare, maxBundleBytes)
	if err != nil {
		return result, nil, err
	}
	return Result{Revision: id.String(), Author: author}, archive, nil
}

// SyncTree reconciles the main branch of the repository to match desired
// exactly (writing desired files and removing any tracked files absent from
// desired). Returns a nil archive when the committed tree already matches.
func SyncTree(data []byte, head, author, message string, desired map[string]string) (Result, []byte, error) {
	var result Result
	paths := make([]string, 0, len(desired))
	for p, content := range desired {
		if !validPath(p) {
			return result, nil, fmt.Errorf("expected a relative file path: %q", p)
		}
		if !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
			return result, nil, fmt.Errorf("memory content must be valid UTF-8 text: %q", p)
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)

	bare := memfs.New()
	var err error
	if head != "" {
		bare, err = unpackBareFS(data)
		if err != nil {
			return result, nil, err
		}
	}
	storage := filesystem.NewStorage(bare, cache.NewObjectLRUDefault())
	var repo *git.Repository
	if head == "" {
		if len(desired) == 0 {
			return Result{}, nil, nil
		}
		repo, err = git.InitWithOptions(storage, memfs.New(), git.InitOptions{DefaultBranch: plumbing.Main})
	} else {
		repo, err = git.Open(storage, memfs.New())
	}
	if err != nil {
		return result, nil, err
	}
	wt, err := repo.Worktree()
	if err != nil {
		return result, nil, err
	}
	if head != "" {
		if err = wt.Checkout(&git.CheckoutOptions{Branch: plumbing.Main, Force: true}); err != nil {
			return result, nil, err
		}
		commit, cErr := repo.CommitObject(plumbing.NewHash(head))
		if cErr != nil {
			return result, nil, cErr
		}
		tree, tErr := commit.Tree()
		if tErr != nil {
			return result, nil, tErr
		}
		var stale []string
		if fErr := tree.Files().ForEach(func(f *object.File) error {
			if _, ok := desired[f.Name]; !ok {
				stale = append(stale, f.Name)
			}
			return nil
		}); fErr != nil {
			return result, nil, fErr
		}
		sort.Strings(stale)
		for _, p := range stale {
			if _, err = wt.Remove(p); err != nil {
				return result, nil, err
			}
		}
	}
	for _, p := range paths {
		dir := path.Dir(p)
		if dir != "." {
			if err = wt.Filesystem.MkdirAll(dir, 0o755); err != nil {
				return result, nil, err
			}
		}
		f, err := wt.Filesystem.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return result, nil, err
		}
		_, writeErr := io.WriteString(f, desired[p])
		closeErr := f.Close()
		if writeErr != nil {
			return result, nil, writeErr
		}
		if closeErr != nil {
			return result, nil, closeErr
		}
		if _, err = wt.Add(p); err != nil {
			return result, nil, err
		}
	}
	status, err := wt.Status()
	if err != nil {
		return result, nil, err
	}
	if status.IsClean() {
		return Result{Revision: head, Author: author}, nil, nil
	}
	if strings.TrimSpace(author) == "" {
		author = "guild"
	}
	if strings.TrimSpace(message) == "" {
		message = "Update memory"
	}
	id, err := wt.Commit(message, &git.CommitOptions{
		Author: &object.Signature{
			Name:  author,
			Email: "memory@guild.example.com",
			When:  time.Now().UTC(),
		},
	})
	if err != nil {
		return result, nil, err
	}
	archive, err := packBareFS(bare, maxBundleBytes)
	if err != nil {
		return result, nil, err
	}
	return Result{Revision: id.String(), Author: author}, archive, nil
}
