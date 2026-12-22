// Package disk holds what the app needs to know about the folders it works in.
package disk

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Boot identifies this run of the machine, or is "" if that is not known. A
// file that was written but not flushed is whole while it is the same, even if
// the app was killed, and may not be after a power cut.
func Boot() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}

// Memory returns how much memory this process may use, or 0 if not known.
func Memory() int64 {
	var most int64
	b, _ := os.ReadFile("/proc/meminfo")
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) == 3 && f[0] == "MemTotal:" {
			most, _ = strconv.ParseInt(f[1], 10, 64)
			most <<= 10
		}
	}
	b, _ = os.ReadFile("/sys/fs/cgroup/memory.max")
	if n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && n < most {
		most = n
	}
	return most
}

// Own returns dir, or a folder inside it if another running copy of the app is
// using it. The lock lasts until the file is closed or the process ends.
func Own(dir string) (string, *os.File, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", nil, err
	}
	f, err := lock(dir)
	if err == nil {
		// Folders of copies that ran beside another and have stopped.
		old, _ := filepath.Glob(filepath.Join(dir, "beside-*"))
		for _, p := range old {
			if g, err := lock(p); err == nil {
				os.RemoveAll(p)
				g.Close()
			}
		}
		return dir, f, nil
	}
	p, err := os.MkdirTemp(dir, "beside-")
	if err != nil {
		return "", nil, err
	}
	f, err = lock(p)
	return p, f, err
}

func lock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "in-use"), os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Copy copies a file, giving up after most. It does not wait for the disk.
func Copy(dst, src string, most time.Duration) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer func() {
		if e := out.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(dst)
		}
	}()
	for end := time.Now().Add(most); ; {
		_, err := io.CopyN(out, in, 16<<20)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if time.Now().After(end) {
			return fmt.Errorf("copying took more than %s", most)
		}
	}
}

// Pin keeps a growing file in memory, so that reading it never waits for the
// disk. It needs leave to lock that much memory.
type Pin struct {
	f    *os.File
	maps [][]byte
	size int64
}

// NewPin prepares to pin path. The file stays open: closing it would drop the
// locks that SQLite holds on it in this process.
func NewPin(path string) (*Pin, error) {
	f, err := os.Open(path)
	return &Pin{f: f}, err
}

// Grow pins what was added since the last call, and returns the size pinned.
func (p *Pin) Grow(ctx context.Context) (int64, error) {
	st, err := p.f.Stat()
	if err != nil {
		return p.size, err
	}
	// Reading first keeps the wait for the disk out of the call that locks,
	// which can hold up the whole process.
	buf := make([]byte, 1<<20)
	const step = 16 << 20
	for p.size < st.Size() {
		if err := ctx.Err(); err != nil {
			return p.size, err
		}
		n := min(step, st.Size()-p.size)
		if n < step && p.size > 0 && n < 1<<20 {
			break // wait until there is more
		}
		for at := int64(0); at < n; at += int64(len(buf)) {
			if _, err := p.f.ReadAt(buf[:min(int64(len(buf)), n-at)], p.size+at); err != nil && err != io.EOF {
				return p.size, err
			}
		}
		n -= n % int64(os.Getpagesize())
		if n == 0 {
			break
		}
		m, err := syscall.Mmap(int(p.f.Fd()), p.size, int(n), syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			return p.size, err
		}
		if err := syscall.Mlock(m); err != nil {
			syscall.Munmap(m)
			return p.size, err
		}
		p.maps = append(p.maps, m)
		p.size += n
	}
	return p.size, nil
}

// Hold pins the file and what is added to it, until ctx ends. what names it in
// the log.
func (p *Pin) Hold(ctx context.Context, log *slog.Logger, what string) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for first := true; ; first = false {
		// Not at the cost of everything else on a small machine.
		if st, err := p.f.Stat(); err != nil || st.Size() > Memory()/8 {
			return
		}
		n, err := p.Grow(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Info("not kept in memory; raise the memlock limit to allow it", "what", what, "err", err)
			return
		}
		if first {
			log.Info("kept in memory", "what", what, "bytes", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Close lets the memory go. Hold must have returned.
func (p *Pin) Close() {
	for _, m := range p.maps {
		syscall.Munmap(m)
	}
	p.maps, p.size = nil, 0
	p.f.Close()
}
