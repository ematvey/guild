package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"guild.dev/server/pkg/harnesspb"
)

const maxRetainedTurnLogs = 64

// turnRecord buffers every ServerFrame emitted during a Turn with strictly
// monotonic seq numbers, persists them to disk for cold recovery, and allows
// concurrent RunTurn reconnects and ResumeStream readers to replay seq > afterSeq
// and tail live frames without gaps or duplicates.
type turnRecord struct {
	turnID    string
	sessionID string
	logPath   string

	mu              sync.Mutex
	frames          []*harnesspb.ServerFrame
	nextSeq         uint64
	done            bool
	notify          chan struct{}
	cancelRequested bool
	cancelReason    string
	cancelFunc      context.CancelFunc
	primeTaskID     string
	cancelPrimeFn   func(primeTaskID string)
	cancelPrimeSent bool
}

func newTurnRecord(turnID, sessionID, logPath string) *turnRecord {
	return &turnRecord{
		turnID:    turnID,
		sessionID: sessionID,
		logPath:   logPath,
		nextSeq:   1,
		notify:    make(chan struct{}),
	}
}

func (r *turnRecord) setCancelHandlers(cancelFunc context.CancelFunc, cancelPrimeFn func(string)) {
	r.mu.Lock()
	r.cancelFunc = cancelFunc
	r.cancelPrimeFn = cancelPrimeFn
	alreadyCanceled := r.cancelRequested
	primeID := r.primeTaskID
	var triggerPrime string
	if alreadyCanceled && primeID != "" && !r.cancelPrimeSent && cancelPrimeFn != nil {
		r.cancelPrimeSent = true
		triggerPrime = primeID
	}
	r.mu.Unlock()

	if alreadyCanceled && cancelFunc != nil {
		cancelFunc()
	}
	if triggerPrime != "" && cancelPrimeFn != nil {
		go cancelPrimeFn(triggerPrime)
	}
}

func (r *turnRecord) setPrimeTaskID(primeTaskID string) {
	if primeTaskID == "" {
		return
	}
	r.mu.Lock()
	if r.primeTaskID != "" {
		r.mu.Unlock()
		return
	}
	r.primeTaskID = primeTaskID
	var fn func(string)
	if r.cancelRequested && !r.cancelPrimeSent && !r.done && r.cancelPrimeFn != nil {
		r.cancelPrimeSent = true
		fn = r.cancelPrimeFn
	}
	r.mu.Unlock()

	if fn != nil {
		go fn(primeTaskID)
	}
}

func (r *turnRecord) requestCancel(reason string) {
	r.mu.Lock()
	r.cancelRequested = true
	if reason != "" {
		r.cancelReason = reason
	}
	cancelFunc := r.cancelFunc
	var (
		primeID string
		primeFn func(string)
	)
	if r.primeTaskID != "" && !r.cancelPrimeSent && !r.done && r.cancelPrimeFn != nil {
		r.cancelPrimeSent = true
		primeID = r.primeTaskID
		primeFn = r.cancelPrimeFn
	}
	r.mu.Unlock()

	if primeFn != nil && primeID != "" {
		go primeFn(primeID)
	}
	if cancelFunc != nil {
		cancelFunc()
	}
}

func (r *turnRecord) isCancelRequested() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancelRequested
}

func (r *turnRecord) emit(frame *harnesspb.ServerFrame) uint64 {
	if frame == nil {
		return 0
	}
	r.mu.Lock()
	seq := r.nextSeq
	r.nextSeq++

	cloned := proto.Clone(frame).(*harnesspb.ServerFrame)
	cloned.Seq = seq
	cloned.TurnId = r.turnID
	if cloned.EmittedAt == nil {
		cloned.EmittedAt = timestamppb.Now()
	}
	r.frames = append(r.frames, cloned)
	logPath := r.logPath
	if logPath != "" {
		appendTurnLogFrame(logPath, cloned)
	}
	close(r.notify)
	r.notify = make(chan struct{})
	r.mu.Unlock()
	return seq
}

func (r *turnRecord) finish() {
	r.mu.Lock()
	if !r.done {
		r.done = true
		close(r.notify)
		r.notify = make(chan struct{})
	}
	r.mu.Unlock()
}

// stream replays all frames with seq > afterSeq and tails live frames until
// the turn finishes or ctx is canceled.
func (r *turnRecord) stream(ctx context.Context, afterSeq uint64, send func(*harnesspb.ServerFrame) error) error {
	cursor := afterSeq
	for {
		r.mu.Lock()
		var batch []*harnesspb.ServerFrame
		for _, f := range r.frames {
			if f.GetSeq() > cursor {
				batch = append(batch, proto.Clone(f).(*harnesspb.ServerFrame))
			}
		}
		done := r.done
		waitCh := r.notify
		r.mu.Unlock()

		for _, f := range batch {
			if err := send(f); err != nil {
				return err
			}
			cursor = f.GetSeq()
		}
		if done {
			return nil
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type turnStore struct {
	mu       sync.Mutex
	turnsDir string
	turns    map[string]*turnRecord
	order    []string
}

func newTurnStore(turnsDir string) *turnStore {
	return &turnStore{
		turnsDir: turnsDir,
		turns:    make(map[string]*turnRecord),
	}
}

func (s *turnStore) setTurnsDir(dir string) {
	s.mu.Lock()
	s.turnsDir = dir
	s.mu.Unlock()
}

func (s *turnStore) getOrCreate(turnID, sessionID string) (*turnRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.turns[turnID]; ok {
		return existing, true
	}
	if s.turnsDir != "" {
		if loaded, ok := loadTurnRecordFromDisk(turnID, sessionID, turnLogPath(s.turnsDir, turnID)); ok {
			s.turns[turnID] = loaded
			s.order = append(s.order, turnID)
			return loaded, true
		}
	}

	var logPath string
	if s.turnsDir != "" {
		_ = os.MkdirAll(s.turnsDir, 0o700)
		logPath = turnLogPath(s.turnsDir, turnID)
	}
	rec := newTurnRecord(turnID, sessionID, logPath)
	s.turns[turnID] = rec
	s.order = append(s.order, turnID)
	s.pruneLocked()
	return rec, false
}

func (s *turnStore) get(turnID string) (*turnRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.turns[turnID]; ok {
		return existing, true
	}
	if s.turnsDir != "" {
		if loaded, ok := loadTurnRecordFromDisk(turnID, "", turnLogPath(s.turnsDir, turnID)); ok {
			s.turns[turnID] = loaded
			s.order = append(s.order, turnID)
			return loaded, true
		}
	}
	return nil, false
}

func (s *turnStore) hasAnyPersistedTurns() bool {
	s.mu.Lock()
	dir := s.turnsDir
	count := len(s.turns)
	s.mu.Unlock()
	if count > 0 {
		return true
	}
	if dir == "" {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".log") {
			return true
		}
	}
	return false
}

func (s *turnStore) pruneLocked() {
	if len(s.order) <= maxRetainedTurnLogs {
		return
	}
	kept := s.order[:0]
	excess := len(s.order) - maxRetainedTurnLogs
	for _, id := range s.order {
		if excess > 0 {
			rec := s.turns[id]
			if rec != nil {
				rec.mu.Lock()
				done := rec.done
				rec.mu.Unlock()
				if done {
					delete(s.turns, id)
					excess--
					continue
				}
			}
		}
		kept = append(kept, id)
	}
	s.order = kept

	if s.turnsDir != "" {
		pruneDiskTurnLogs(s.turnsDir, maxRetainedTurnLogs)
	}
}

func turnLogPath(turnsDir, turnID string) string {
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, turnID)
	if safe == "" {
		safe = "turn"
	}
	return filepath.Join(turnsDir, safe+".log")
}

func appendTurnLogFrame(path string, frame *harnesspb.ServerFrame) {
	raw, err := proto.Marshal(frame)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	line := base64.StdEncoding.EncodeToString(raw) + "\n"
	_, _ = f.WriteString(line)
}

func loadTurnRecordFromDisk(turnID, sessionID, path string) (*turnRecord, bool) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
		return nil, false
	}
	defer f.Close()

	rec := newTurnRecord(turnID, sessionID, path)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 8<<20)
	var maxSeq uint64
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			continue
		}
		var frame harnesspb.ServerFrame
		if err := proto.Unmarshal(raw, &frame); err != nil {
			continue
		}
		if frame.GetSeq() > maxSeq {
			maxSeq = frame.GetSeq()
		}
		rec.frames = append(rec.frames, &frame)
	}
	if len(rec.frames) == 0 {
		return nil, false
	}
	rec.nextSeq = maxSeq + 1
	rec.done = true
	return rec, true
}

func pruneDiskTurnLogs(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fileItem struct {
		path    string
		modTime int64
	}
	var logs []fileItem
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".log") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		logs = append(logs, fileItem{
			path:    filepath.Join(dir, entry.Name()),
			modTime: info.ModTime().UnixNano(),
		})
	}
	if len(logs) <= keep {
		return
	}
	sort.Slice(logs, func(i, j int) bool {
		return logs[i].modTime < logs[j].modTime
	})
	for _, item := range logs[:len(logs)-keep] {
		_ = os.Remove(item.path)
	}
}
