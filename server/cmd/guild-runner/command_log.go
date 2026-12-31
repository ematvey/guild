package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/google/uuid"
	"guild.dev/server/pkg/machines"
)

// stdout and stderr are drained concurrently. Keep small results in memory
// and spill both streams to one workspace file before the model loses data.
type commandLog struct {
	mu     sync.Mutex
	folder string
	prefix bytes.Buffer
	path   string
	file   *os.File
	err    error
}

func (l *commandLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err == nil {
		if l.file == nil && l.prefix.Len()+len(p) <= machines.MaxExecOutputBytes-32 {
			return l.prefix.Write(p)
		}
		if l.file == nil {
			l.err = l.open()
		}
		if l.err == nil {
			_, l.err = l.file.Write(p)
		}
	}
	// A read-only workspace must not stop the command or block its pipes.
	return len(p), nil
}

func (l *commandLog) open() error {
	root, err := os.OpenRoot(l.folder)
	if err != nil {
		return err
	}
	defer root.Close()
	const dir = ".guild/full-output"
	if err = root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	ignore, err := root.OpenFile(dir+"/.gitignore", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		_, err = ignore.WriteString("*\n")
		err = errors.Join(err, ignore.Close())
	}
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	l.path = dir + "/" + uuid.NewString() + ".log"
	l.file, err = root.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = l.prefix.WriteTo(l.file)
	return err
}

func (l *commandLog) finish() string {
	if l.file != nil {
		l.err = errors.Join(l.err, l.file.Close())
	}
	if l.err != nil {
		return fmt.Sprintf("\nFull output unavailable: %v", l.err)
	}
	if l.path != "" {
		return "\nFull output: " + l.path
	}
	return ""
}
