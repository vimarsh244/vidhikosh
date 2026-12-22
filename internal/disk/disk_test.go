package disk

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOwn(t *testing.T) {
	d := t.TempDir()
	a, fa, err := Own(d)
	if err != nil || a != d {
		t.Fatal(a, err)
	}
	b, fb, err := Own(d)
	if err != nil || b == d || filepath.Dir(b) != d {
		t.Fatalf("a second copy got %s: %v", b, err)
	}
	c, fc, err := Own(d)
	if err != nil || c == b || c == d {
		t.Fatalf("a third copy got %s: %v", c, err)
	}
	fa.Close()
	fc.Close()
	// The next one gets the folder, and tidies only what is not in use.
	e, fe, err := Own(d)
	if err != nil || e != d {
		t.Fatal(e, err)
	}
	defer fe.Close()
	if _, err := os.Stat(b); err != nil {
		t.Error("removed a folder that is in use")
	}
	if _, err := os.Stat(c); err == nil {
		t.Error("kept a folder that is not")
	}
	fb.Close()
}

func TestCopy(t *testing.T) {
	d := t.TempDir()
	want := bytes.Repeat([]byte("0123456789abcdef"), 3<<20) // more than one step
	src, dst := filepath.Join(d, "a"), filepath.Join(d, "b")
	if err := os.WriteFile(src, want, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Copy(dst, src, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); !bytes.Equal(got, want) {
		t.Fatal("the copy differs")
	}
	if err := Copy(dst, src, 0); err == nil {
		t.Fatal("did not give up")
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("left half a copy")
	}
}

func TestPinFollowsGrowth(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(p, make([]byte, 3<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	pin, err := NewPin(p)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	n, err := pin.Grow(t.Context())
	if err != nil {
		t.Skip("this user may not lock memory: ", err)
	}
	if n != 3<<20 {
		t.Fatalf("pinned %d", n)
	}
	os.Truncate(p, 5<<20)
	if n, err := pin.Grow(t.Context()); err != nil || n != 5<<20 {
		t.Fatalf("pinned %d after it grew: %v", n, err)
	}
}

func TestMemoryAndBoot(t *testing.T) {
	if Memory() <= 0 || Boot() == "" || Boot() != Boot() {
		t.Error(Memory(), Boot())
	}
}
