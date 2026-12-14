package perfmcp

import (
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
)

// genRoot is a root on a filesystem that reports inode generations, or a
// skip: tmpfs does not, and it does not reuse inode numbers either.
func genRoot(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	writeFile(t, root, "probe", "x")
	f, _, err := openNoFollow(root, "probe")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if g, err := fileGen(f); err != nil || g == 0 {
		t.Skip("this filesystem reports no inode generation")
	}
	return root, dir
}

// TestAFileOfAnotherGenerationIsNotOurs: ext4 gives a new file a freed
// inode's number at once, so a byte-identical file written where ours was
// has our device, inode, size and digest. Its generation differs, and it
// is not removed.
func TestAFileOfAnotherGenerationIsNotOurs(t *testing.T) {
	root, _ := genRoot(t)
	writeFile(t, root, "f", "ours")
	want := recordedIdentity(t, root, "f")
	if want.Gen == 0 {
		t.Fatal("the recorded identity has no generation")
	}
	want.Gen++
	removed, left, err := removeByIdentity(root, "f", want)
	if removed || err != nil {
		t.Fatalf("removed %v, left %q, err %v", removed, left, err)
	}
	if got, err := root.ReadFile("f"); err != nil || string(got) != "ours" {
		t.Fatalf("f is %q, %v", got, err)
	}
	want.Gen--
	if removed, left, err := removeByIdentity(root, "f", want); !removed || left != "" || err != nil {
		t.Fatalf("our own file: removed %v, left %q, err %v", removed, left, err)
	}
}

// TestIdentitiesReadFromBytesCarryTheGeneration: an identity taken while
// reading the file records its generation.
func TestIdentitiesReadFromBytesCarryTheGeneration(t *testing.T) {
	root, _ := genRoot(t)
	writeFile(t, root, "f", "ours")
	_, fi, gen, err := readSmall(root, "f", 64)
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := openNoFollow(root, "f")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if want, _ := fileGen(f); gen != want || identityOfGen("f", fi, gen).Gen != want {
		t.Fatalf("generation %d, want %d", gen, want)
	}
}

// TestAKnownGenerationThatCannotBeReadKeepsTheFile: a record with a
// generation is proof only with that generation read back; a read that
// fails leaves the file, whatever its contents.
func TestAKnownGenerationThatCannotBeReadKeepsTheFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	writeFile(t, root, "f", "ours")
	want := recordedIdentity(t, root, "f")
	want.Gen = 7
	genOf = func(*os.File) (uint32, error) { return 0, syscall.EIO }
	defer func() { genOf = fileGen }()
	if removed, left, err := removeByIdentity(root, "f", want); removed || left == "" || err != nil {
		t.Fatalf("removed %v, left %q, err %v", removed, left, err)
	}
	if got, err := root.ReadFile("f"); err != nil || string(got) != "ours" {
		t.Fatalf("f is %q, %v", got, err)
	}
}

// TestAStagingDirectoryOfAnotherGenerationIsLeft: a directory at the
// staging name with the recorded device and inode but another generation
// is a later directory, and a file in it named like an output stays.
func TestAStagingDirectoryOfAnotherGenerationIsLeft(t *testing.T) {
	var gen atomic.Uint32
	gen.Store(7)
	genOf = func(*os.File) (uint32, error) { return gen.Load(), nil }
	defer func() { genOf = fileGen }()
	s, d, clk, r := crashedIntent(t)
	if r.txn.in.StagingGen != 7 {
		t.Fatalf("staging generation %d, want 7", r.txn.in.StagingGen)
	}
	staging := filepath.Join(d.root.Name(), "adhoc", r.txn.in.Staging)
	mustWrite(t, filepath.Join(staging, "cpu.pb.gz"), []byte("user"))
	gen.Store(8)
	notes := crashRecover(t, s, d, clk)
	if got, err := os.ReadFile(filepath.Join(staging, "cpu.pb.gz")); err != nil || string(got) != "user" {
		t.Fatalf("the later directory's file is %q, %v (notes %q)", got, err, notes)
	}
}

// TestAGenerationReadFailureWhileRecordingFailsTheRecord: a generation
// that cannot be read for a reason other than an unsupported filesystem
// is not recorded as none: the capture does not commit, and a read of
// a small file fails.
func TestAGenerationReadFailureWhileRecordingFailsTheRecord(t *testing.T) {
	genOf = func(*os.File) (uint32, error) { return 0, syscall.EIO }
	defer func() { genOf = fileGen }()
	s, d, _ := newCaptureServer(t)
	if r := drive(t, s, d, capCase{}); r.committed || r.err == nil {
		t.Fatalf("committed %v, err %v", r.committed, r.err)
	}

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	writeFile(t, root, "f", "ours")
	if _, _, _, err := readSmall(root, "f", 64); err == nil {
		t.Fatal("readSmall recorded no generation after a failed read")
	}
}

// TestAnUnsupportedGenerationIsRecordedAsNone: a filesystem that reports
// no generation records none, and the capture commits.
func TestAnUnsupportedGenerationIsRecordedAsNone(t *testing.T) {
	genOf = func(*os.File) (uint32, error) { return 0, errNoGeneration }
	defer func() { genOf = fileGen }()
	s, d, _ := newCaptureServer(t)
	r := drive(t, s, d, capCase{})
	if !r.committed || r.err != nil {
		t.Fatalf("committed %v, err %v", r.committed, r.err)
	}
	if r.txn.in.StagingGen != 0 || slices.ContainsFunc(r.txn.in.Files, func(f fileIdentity) bool { return f.Gen != 0 }) {
		t.Fatalf("generations recorded on a filesystem without them: staging %d, files %+v", r.txn.in.StagingGen, r.txn.in.Files)
	}
}

// TestAWriteWhoseGenerationCannotBeReadIsLeft: the identity of a file whose
// generation could not be read is not proof, so the failed write's cleanup
// does not remove the file by it.
func TestAWriteWhoseGenerationCannotBeReadIsLeft(t *testing.T) {
	s, _, _ := newCaptureServer(t)
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	genOf = func(*os.File) (uint32, error) { return 0, syscall.EIO }
	defer func() { genOf = fileGen }()
	if _, err := s.writeNewFile(root, "f", []byte("ours"), "test"); err == nil {
		t.Fatal("the write succeeded with an unreadable generation")
	}
	if got, err := root.ReadFile("f"); err != nil || string(got) != "ours" {
		t.Fatalf("f is %q, %v: removed by an identity without its generation", got, err)
	}
}

// TestAStagingDirectoryWhoseGenerationCannotBeReadIsNotRecorded: staging
// fails, and its device and inode are not recorded without the
// generation, so the rollback has nothing to remove it by.
func TestAStagingDirectoryWhoseGenerationCannotBeReadIsNotRecorded(t *testing.T) {
	genOf = func(f *os.File) (uint32, error) {
		if fi, err := f.Stat(); err == nil && fi.IsDir() {
			return 0, syscall.EIO
		}
		return 0, errNoGeneration
	}
	defer func() { genOf = fileGen }()
	s, d, _ := newCaptureServer(t)
	r := drive(t, s, d, capCase{})
	if r.committed || r.err == nil {
		t.Fatalf("committed %v, err %v", r.committed, r.err)
	}
	if r.txn == nil {
		t.Fatal("no transaction")
	}
	if r.txn.in.StagingDev != 0 || r.txn.in.StagingIno != 0 {
		t.Fatalf("staging recorded as dev %d ino %d without its generation", r.txn.in.StagingDev, r.txn.in.StagingIno)
	}
}
