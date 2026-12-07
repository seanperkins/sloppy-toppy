package jsonl

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"time"
)

type fileEntry struct {
	dev     uint64
	ino     uint64
	offset  int64
	size    int64
	modTime time.Time
}

// TailCache tracks file offsets and inodes so repeated polls only parse newly
// appended complete lines rather than re-reading entire JSONL transcripts.
type TailCache struct {
	mu      sync.Mutex
	entries map[string]*fileEntry
}

// NewTailCache creates an empty incremental tail cache.
func NewTailCache() *TailCache {
	return &TailCache{entries: map[string]*fileEntry{}}
}

// Read incrementally reads complete newline-terminated lines from path.
//
// Non-regular files (such as FIFOs/named pipes) are rejected without blocking
// using O_NONBLOCK. Identity and size are verified on the opened file
// descriptor so concurrent rotation or replacement always resets cleanly to
// offset 0 rather than attaching stale totals to a new file.
func (c *TailCache) Read(path string, maxLine int, onReset func(), onLine func(line []byte, truncated bool)) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	dev, ino := fileIdentity(info)

	c.mu.Lock()
	ent, ok := c.entries[path]
	if ok && ent.dev == dev && ent.ino == ino && ent.size == info.Size() && ent.modTime.Equal(info.ModTime()) {
		c.mu.Unlock()
		return false, nil
	}
	var cachedDev, cachedIno uint64
	var cachedOffset int64
	hasCached := ok
	if ok {
		cachedDev, cachedIno, cachedOffset = ent.dev, ent.ino, ent.offset
	}
	c.mu.Unlock()

	// Open non-blocking so a swapped FIFO can never stall the poll loop.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()

	// Re-stat the opened fd to verify regularity and match identity against the
	// cached offset before deciding whether to seek or reset.
	finfo, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !finfo.Mode().IsRegular() {
		return false, nil
	}
	fdev, fino := fileIdentity(finfo)

	reset := true
	var startOffset int64
	if hasCached && cachedDev == fdev && cachedIno == fino && finfo.Size() >= cachedOffset {
		startOffset = cachedOffset
		reset = false
	}

	if reset {
		if onReset != nil {
			onReset()
		}
		startOffset = 0
	} else if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			if onReset != nil {
				onReset()
			}
			startOffset = 0
			_, _ = f.Seek(0, io.SeekStart)
		}
	}

	rd := bufio.NewReaderSize(f, ReaderBufBytes)
	offset := startOffset
	var readErr error
	for {
		line, consumed, hasNewline, truncated, err := readBoundedLine(rd, maxLine)
		if hasNewline {
			offset += consumed
			if onLine != nil {
				onLine(line, truncated)
			}
		} else if len(line) > 0 && errors.Is(err, io.EOF) {
			// Trailing line without a newline yet: leave offset before it so
			// the next poll reads the completed line once the writer flushes.
			break
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	c.mu.Lock()
	c.entries[path] = &fileEntry{
		dev:     fdev,
		ino:     fino,
		offset:  offset,
		size:    finfo.Size(),
		modTime: finfo.ModTime(),
	}
	c.mu.Unlock()
	return true, readErr
}

// Prune drops cached entries whose paths are not in keep.
func (c *TailCache) Prune(keep map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for p := range c.entries {
		if !keep[p] {
			delete(c.entries, p)
		}
	}
}

func fileIdentity(info os.FileInfo) (dev, ino uint64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return uint64(st.Dev), uint64(st.Ino)
	}
	return 0, 0
}

func readBoundedLine(r *bufio.Reader, max int) (line []byte, consumed int64, hasNewline bool, truncated bool, err error) {
	for {
		frag, ferr := r.ReadSlice('\n')
		consumed += int64(len(frag))
		if ferr == nil {
			hasNewline = true
			frag = bytes.TrimSuffix(frag, []byte{'\n'})
			frag = bytes.TrimSuffix(frag, []byte{'\r'})
		}
		if len(frag) > 0 {
			if len(line)+len(frag) <= max {
				line = append(line, frag...)
			} else {
				truncated = true
			}
		}
		if errors.Is(ferr, bufio.ErrBufferFull) {
			continue
		}
		return line, consumed, hasNewline, truncated, ferr
	}
}
