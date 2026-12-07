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
// If the file is unchanged (same inode, size, and modtime), Read returns
// (false, nil) without opening or reading the file. If the file is new,
// truncated, or replaced (inode changed), onReset is called and reading starts
// from byte 0. Partial trailing lines without a terminating '\n' do not advance
// the cached offset so they are re-read cleanly once the writer finishes them.
func (c *TailCache) Read(path string, maxLine int, onReset func(), onLine func(line []byte, truncated bool)) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	dev, ino := fileIdentity(info)

	c.mu.Lock()
	ent, ok := c.entries[path]
	if ok && ent.dev == dev && ent.ino == ino && ent.size == info.Size() && ent.modTime.Equal(info.ModTime()) {
		c.mu.Unlock()
		return false, nil
	}
	var startOffset int64
	reset := true
	if ok && ent.dev == dev && ent.ino == ino && info.Size() >= ent.offset {
		startOffset = ent.offset
		reset = false
	}
	c.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	// Re-stat the opened fd so identity and size match the stream we read.
	finfo, err := f.Stat()
	if err != nil {
		return false, err
	}
	dev, ino = fileIdentity(finfo)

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
		dev:     dev,
		ino:     ino,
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

// readBoundedLine reads up to the next '\n', returning exact raw bytes consumed
// (including '\r' and '\n') while capping retained memory at max bytes.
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
