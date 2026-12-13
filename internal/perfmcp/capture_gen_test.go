package perfmcp

import (
	"os"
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
	if fileGen(f) == 0 {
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
	if want := fileGen(f); gen != want || identityOfGen("f", fi, gen).Gen != want {
		t.Fatalf("generation %d, want %d", gen, want)
	}
}
