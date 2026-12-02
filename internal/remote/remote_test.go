package remote

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSendFileProtocolCopiesWholeFileAndTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifact.bin")
	contents := []byte("complete artifact contents")
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	acks := bufio.NewReader(strings.NewReader("\x00\x00\x00\x00"))
	if err := sendFileProtocol(bufio.NewWriter(&wire), acks, path, "artifact.bin"); err != nil {
		t.Fatal(err)
	}
	want := append([]byte("T1700000000 0 1700000000 0\nC0644 26 artifact.bin\n"), contents...)
	want = append(want, 0)
	if !bytes.Equal(wire.Bytes(), want) {
		t.Fatalf("SCP stream = %q, want %q", wire.Bytes(), want)
	}
}

func TestReceiveEntriesCreatesDirectoryAtDestination(t *testing.T) {
	mtime := time.Unix(1_700_000_000, 0)
	wire := "T1700000000 0 1700000000 0\nD0755 0 dist\nT1700000010 0 1700000010 0\nC0644 4 app\nbin!\x00E\nE\n"
	destination := filepath.Join(t.TempDir(), "download")
	var acknowledgements bytes.Buffer
	if err := receiveEntries(bufio.NewWriter(&acknowledgements), bufio.NewReader(strings.NewReader(wire)), destination, true, nil, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(destination, "app"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "bin!" {
		t.Fatalf("downloaded content = %q", data)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Unix() != mtime.Unix() {
		t.Fatalf("directory mtime = %d", info.ModTime().Unix())
	}
}

func TestReceiveEntriesSkipsMatchingFileAndCopiesChangedFile(t *testing.T) {
	mtime := time.Unix(1_700_000_000, 0)
	local := filepath.Join(t.TempDir(), "artifact.bin")
	if err := os.WriteFile(local, []byte("same"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(local, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	wire := "T1700000000 0 1700000000 0\nC0644 4 artifact.bin\nsame\x00E\n"
	var acknowledgements bytes.Buffer
	if err := receiveEntries(bufio.NewWriter(&acknowledgements), bufio.NewReader(strings.NewReader(wire)), local, true, nil, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "same" {
		t.Fatalf("matching file content changed: %q", data)
	}
	if acknowledgements.Len() != 4 {
		t.Fatalf("acknowledgement count = %d, want 4", acknowledgements.Len())
	}

	changed := "T1700000010 0 1700000010 0\nC0644 7 artifact.bin\nupdated\x00E\n"
	acknowledgements.Reset()
	if err := receiveEntries(bufio.NewWriter(&acknowledgements), bufio.NewReader(strings.NewReader(changed)), local, true, nil, false); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "updated" {
		t.Fatalf("changed file content = %q", data)
	}
	info, err := os.Stat(local)
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Unix() != 1_700_000_010 {
		t.Fatalf("mtime = %d", info.ModTime().Unix())
	}
}
