// Package gitmemory stores versioned text files in compressed bare Git repositories.
package gitmemory

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/memfs"
)

const (
	maxBundleBytes          = 16 << 20
	maxUnpackedArchiveBytes = 64 << 20
	maxUnpackedEntryBytes   = 4 << 20
	maxUnpackedEntries      = 4096
)

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int64
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit > 0 && int64(l.buf.Len()+len(p)) > l.limit {
		return 0, fmt.Errorf("memory git bundle size exceeds limit (%d bytes)", l.limit)
	}
	return l.buf.Write(p)
}

func packBareFS(fs billy.Filesystem, maxBytes int64) ([]byte, error) {
	lb := &limitedBuffer{limit: maxBytes}
	gz := gzip.NewWriter(lb)
	tw := tar.NewWriter(gz)

	var totalRaw int64
	entryCount := 0

	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := fs.ReadDir(dir)
		if err != nil {
			return err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			entryCount++
			if entryCount > maxUnpackedEntries {
				return fmt.Errorf("memory git archive exceeds maximum entry count (%d)", maxUnpackedEntries)
			}
			rel := e.Name()
			if dir != "" && dir != "." {
				rel = dir + "/" + e.Name()
			}
			if e.IsDir() {
				if err := tw.WriteHeader(&tar.Header{
					Name:     rel + "/",
					Mode:     0o755,
					Typeflag: tar.TypeDir,
					ModTime:  e.ModTime(),
				}); err != nil {
					return err
				}
				if err := walk(rel); err != nil {
					return err
				}
				continue
			}
			f, err := fs.Open(rel)
			if err != nil {
				return err
			}
			data, rerr := io.ReadAll(io.LimitReader(f, maxUnpackedEntryBytes+1))
			_ = f.Close()
			if rerr != nil {
				return rerr
			}
			if int64(len(data)) > maxUnpackedEntryBytes {
				return fmt.Errorf("memory git object %s exceeds maximum entry size", rel)
			}
			totalRaw += int64(len(data))
			if totalRaw > maxUnpackedArchiveBytes {
				return fmt.Errorf("memory git expanded size exceeds limit (%d bytes)", maxUnpackedArchiveBytes)
			}
			if err := tw.WriteHeader(&tar.Header{
				Name:     rel,
				Mode:     0o644,
				Size:     int64(len(data)),
				Typeflag: tar.TypeReg,
				ModTime:  e.ModTime(),
			}); err != nil {
				return err
			}
			if _, err := tw.Write(data); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walk(""); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return lb.buf.Bytes(), nil
}

func unpackBareFS(data []byte) (billy.Filesystem, error) {
	bareFS := memfs.New()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)

	var totalBytes int64
	entryCount := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		entryCount++
		if entryCount > maxUnpackedEntries {
			return nil, fmt.Errorf("memory archive exceeds max entries (%d)", maxUnpackedEntries)
		}
		name := strings.TrimPrefix(path.Clean(strings.ReplaceAll(hdr.Name, "\\", "/")), "/")
		if name == "." || name == "" {
			continue
		}
		if strings.HasPrefix(name, "..") || strings.Contains(name, "/../") {
			return nil, fmt.Errorf("invalid archive path %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := bareFS.MkdirAll(name, 0o755); err != nil {
				return nil, err
			}
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxUnpackedEntryBytes {
				return nil, fmt.Errorf("archive entry %q exceeds max size", name)
			}
			if dir := path.Dir(name); dir != "." && dir != "/" {
				if err := bareFS.MkdirAll(dir, 0o755); err != nil {
					return nil, err
				}
			}
			f, err := bareFS.OpenFile(name, 0x242 /* O_RDWR|O_CREATE|O_TRUNC */, 0o644)
			if err != nil {
				return nil, err
			}
			remaining := maxUnpackedArchiveBytes - totalBytes
			if remaining < 0 {
				_ = f.Close()
				return nil, fmt.Errorf("memory archive expanded size exceeds limit")
			}
			entryLimit := min(maxUnpackedEntryBytes, remaining)
			n, copyErr := io.Copy(f, io.LimitReader(tr, entryLimit+1))
			closeErr := f.Close()
			if copyErr != nil {
				return nil, copyErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			if n > entryLimit {
				return nil, fmt.Errorf("memory archive expanded size exceeds limit (%d bytes)", maxUnpackedArchiveBytes)
			}
			totalBytes += n
		default:
			return nil, fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, name)
		}
	}
	return bareFS, nil
}
