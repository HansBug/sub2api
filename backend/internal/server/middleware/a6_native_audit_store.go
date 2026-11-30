package middleware

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

var errA6AuditFile = errors.New("invalid native audit segment")

type a6AuditSink struct {
	dir         string
	segmentSize int64
	retain      int
	lastError   atomic.Int64
}

func (s *a6AuditSink) report(err error) {
	now := time.Now().Unix()
	prev := s.lastError.Load()
	if now-prev >= 60 && s.lastError.CompareAndSwap(prev, now) {
		log.Printf("native A6 audit append failed: %v", err)
	}
}

type a6Segment struct {
	day, name string
	index     int
}

func a6ParseSegment(name string) (a6Segment, bool) {
	key := a6Segment{name: name}
	if !strings.HasSuffix(name, ".jsonl") {
		return key, false
	}
	prefix := strings.TrimSuffix(name, ".jsonl")
	day, number, extra := strings.Cut(prefix, ".")
	if len(day) != 10 {
		return key, false
	}
	if _, err := time.Parse("2006-01-02", day); err != nil {
		return key, false
	}
	key.day = day
	if extra {
		n, err := strconv.Atoi(number)
		if err != nil || n < 1 || n > 9999 || fmt.Sprintf("%04d", n) != number {
			return key, false
		}
		key.index = n
	}
	return key, true
}

func a6OpenSegment(dirfd int, name string) (*os.File, int64, error) {
	fd, err := unix.Openat(dirfd, name, unix.O_RDWR|unix.O_APPEND|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0640)
	if err != nil {
		return nil, 0, err
	}
	f := os.NewFile(uintptr(fd), name)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Mode&0137 != 0 {
		_ = f.Close()
		return nil, 0, errA6AuditFile
	}
	return f, st.Size, nil
}

// The directory is the writer lock. Concurrent native instances can open the
// same local volume. Append uses one write, never renames an active file, and
// removes only regular segments in the native namespace.
func (s *a6AuditSink) append(end time.Time, row a6AuditRecord) (err error) {
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err = os.MkdirAll(s.dir, 0750); err != nil {
		return err
	}
	dirfd, err := unix.Open(s.dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(dirfd), s.dir)
	defer func() {
		if closeErr := dir.Close(); err == nil {
			err = closeErr
		}
	}()
	if err = unix.Flock(dirfd, unix.LOCK_EX); err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	day := end.UTC().Format("2006-01-02")
	current := a6Segment{day: day, name: day + ".jsonl"}
	var keys []a6Segment
	for _, entry := range entries {
		key, ok := a6ParseSegment(entry.Name())
		if !ok {
			continue
		}
		if !entry.Type().IsRegular() {
			if key.day == day {
				return errA6AuditFile
			}
			continue
		}
		keys = append(keys, key)
		if key.day == day && key.index >= current.index {
			current = key
		}
	}
	f, size, err := a6OpenSegment(dirfd, current.name)
	if err != nil {
		return err
	}
	var tail [1]byte
	if size > 0 {
		if _, err = f.ReadAt(tail[:], size-1); err != nil {
			_ = f.Close()
			return err
		}
	}
	// A partial final write is left append-only. New rows start in the next
	// segment so readers can still trust every complete newline-delimited row.
	if size > 0 && (size+int64(len(data)) > s.segmentSize || tail[0] != '\n') {
		if err = f.Close(); err != nil {
			return err
		}
		current.index++
		if current.index > 9999 {
			return errA6AuditFile
		}
		current.name = fmt.Sprintf("%s.%04d.jsonl", day, current.index)
		f, _, err = a6OpenSegment(dirfd, current.name)
		if err != nil {
			return err
		}
	}
	n, err := f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	if closeErr != nil {
		return closeErr
	}
	// Include the just-written segment exactly once before enforcing both caps.
	found := false
	for _, key := range keys {
		if key.name == current.name {
			found = true
			break
		}
	}
	if !found {
		keys = append(keys, current)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].day != keys[j].day {
			return keys[i].day < keys[j].day
		}
		return keys[i].index < keys[j].index
	})
	expire := end.UTC().AddDate(0, 0, -13).Format("2006-01-02")
	for i, k := range keys {
		if k.day >= expire && i >= len(keys)-s.retain {
			break
		}
		if err = unix.Unlinkat(dirfd, k.name, 0); err != nil {
			return err
		}
	}
	return nil
}
