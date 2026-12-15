package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func reviewApp(t *testing.T, home string) (*app, *bytes.Buffer) {
	var out bytes.Buffer
	return &app{home: home, uid: os.Getuid(), cfgPath: filepath.Join(t.TempDir(), "missing.toml"), out: &out}, &out
}

func TestReviewRMRejectsENOTDIRForms(t *testing.T) {
	home := t.TempDir()
	regular := filepath.Join(home, "regular")
	x := filepath.Join(home, "x")
	for _, p := range []string{regular, x} {
		if err := os.WriteFile(p, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, arg := range []string{regular + "/../x", x + "/", x + "/."} {
		a, out := reviewApp(t, home)
		err := a.rmCmd(context.Background(), []string{arg})
		if err == nil {
			t.Errorf("rm %q succeeded: %s", arg, out.String())
		}
		t.Logf("rm %q -> %v; out=%q", arg, err, out.String())
	}
	for _, p := range []string{regular, x} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s gone: %v", p, err)
		}
	}
}

// Second path invalid: nothing removed for the first valid one.
func TestReviewRMValidatesAllBeforeRemoving(t *testing.T) {
	home := t.TempDir()
	good := filepath.Join(home, "good")
	if err := os.WriteFile(good, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, _ := reviewApp(t, home)
	if err := a.rmCmd(context.Background(), []string{good, "/etc/passwd"}); err == nil {
		t.Fatal("accepted")
	}
	if _, err := os.Lstat(good); err != nil {
		t.Fatalf("good removed: %v", err)
	}
}

func TestReviewRMForbidden(t *testing.T) {
	home := t.TempDir()
	for _, arg := range []string{"/", home, filepath.Dir(home), home + "/.", home + "/sub/..", "/etc", "/usr/bin/ls", "/var/log"} {
		if arg == home+"/sub/.." {
			_ = os.Mkdir(filepath.Join(home, "sub"), 0o700)
		}
		if _, err := validateRMPath(arg, home); err == nil {
			t.Errorf("accepted %q", arg)
		}
	}
	// /tmp and /var/tmp themselves pass validation; refusal comes only from root ownership.
	for _, arg := range []string{"/tmp", "/var/tmp"} {
		p, err := validateRMPath(arg, "/home/nobody-review")
		t.Logf("validate %s -> %q %v", arg, p, err)
	}
}

func TestReviewRMSymlinkArgumentRemovesTarget(t *testing.T) {
	home := t.TempDir()
	data := filepath.Join(home, "precious")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "f"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "cache-link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	a, out := reviewApp(t, home)
	err := a.rmCmd(context.Background(), []string{link})
	_, linkErr := os.Lstat(link)
	_, dataErr := os.Lstat(data)
	t.Logf("rm link err=%v out=%q; link exists=%v; target exists=%v", err, out.String(), linkErr == nil, dataErr == nil)
	if linkErr == nil {
		t.Errorf("symlink itself was not removed")
	}
	if dataErr != nil {
		t.Errorf("symlink target removed instead of the link (rm(1) removes only the link)")
	}
}

func TestRMSymlinkDirectoryTargetsAreUnlinkedWithoutFollowing(t *testing.T) {
	home := t.TempDir()
	keep := filepath.Join(home, "keep")
	if err := os.WriteFile(keep, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "home-link")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	if _, err := validateRMPath(link, home); err != nil {
		t.Fatalf("rejected a link that is unlinked without following: %v", err)
	}
	outsideLink := filepath.Join(home, "etc-link")
	if err := os.Symlink("/etc", outsideLink); err != nil {
		t.Fatal(err)
	}
	if _, err := validateRMPath(outsideLink, home); err != nil {
		t.Fatalf("rejected outside-target link that is unlinked without following: %v", err)
	}
	a, _ := reviewApp(t, home)
	if err := a.rmCmd(context.Background(), []string{link, outsideLink}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, outsideLink} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("link remains at %s: %v", path, err)
		}
	}
	if got, err := os.ReadFile(keep); err != nil || string(got) != "safe" {
		t.Fatalf("HOME target changed: %q, %v", got, err)
	}
}

func TestReviewRMSummaryOnce(t *testing.T) {
	home := t.TempDir()
	d := filepath.Join(home, "tree")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(d, string(rune('a'+i))), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, out := reviewApp(t, home)
	if err := a.rmCmd(context.Background(), []string{"-batch", "2", "-wait", "0s", d}); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "Итог:"); n != 1 {
		t.Fatalf("summary %d times: %q", n, out.String())
	}
	t.Logf("out=%q", out.String())
}

func TestReviewCleanOldFreshAndForeign(t *testing.T) {
	root := t.TempDir()
	cutoff := time.Now().Add(-time.Hour)
	old := time.Now().Add(-48 * time.Hour)
	mk := func(name string, at, mt time.Time) string {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, mt); err != nil {
			t.Fatal(err)
		}
		return p
	}
	freshM := mk("fresh-mtime", old, time.Now())
	freshA := mk("fresh-atime", time.Now(), old)
	oldF := mk("old", old, old)
	// foreign: wanted uid differs from owner
	c := cleanOld(root, cutoff, os.Getuid()+1)
	for _, p := range []string{freshM, freshA, oldF} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("foreign-uid pass removed %s", p)
		}
	}
	if c.files != 0 {
		t.Fatalf("foreign files=%d", c.files)
	}
	c = cleanOld(root, cutoff, os.Getuid())
	for _, p := range []string{freshM, freshA} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("fresh removed %s", p)
		}
	}
	if _, err := os.Lstat(oldF); err == nil {
		t.Fatal("old kept")
	}
	if c.files != 1 {
		t.Fatalf("files=%d", c.files)
	}
}

func TestReviewCleanOldBlocksAccounting(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "sparse")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	var st syscall.Stat_t
	if err := syscall.Stat(p, &st); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	c := cleanOld(root, time.Now().Add(-time.Hour), os.Getuid())
	if c.files != 1 || c.freed != st.Blocks*512 || c.freed >= 1<<30 {
		t.Fatalf("files=%d freed=%d blocks=%d", c.files, c.freed, st.Blocks*512)
	}
}
