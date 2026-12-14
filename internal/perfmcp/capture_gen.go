package perfmcp

import (
	"errors"
	"os"
)

// errNoGeneration is a filesystem that reports no inode generation.
var errNoGeneration = errors.New("the filesystem reports no inode generation")

// genOf reads an open file's inode generation; a seam for tests.
var genOf = fileGen

// recordGen is the generation to record for f: 0 on a filesystem that
// reports none, where a record keeps the device, inode, size and digest
// rule. Any other failure is returned: a record without the generation
// the filesystem has would pass where it should not.
func recordGen(f *os.File) (uint32, error) {
	g, err := genOf(f)
	if errors.Is(err, errNoGeneration) {
		return 0, nil
	}
	return g, err
}

// genWhy says why the open file f is not of the recorded generation want,
// "" when it is or when nothing was recorded. A recorded generation that
// cannot be read back proves nothing, so the file is not the recorded one.
func genWhy(f *os.File, want uint32) string {
	if want == 0 {
		return ""
	}
	g, err := genOf(f)
	switch {
	case err != nil:
		return "its inode generation cannot be read: " + err.Error()
	case g != want:
		return "a later file under the recorded inode number"
	}
	return ""
}
