package remote

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

type pipeReadWriteCloser struct {
	io.Reader
	io.WriteCloser
}

func (p pipeReadWriteCloser) Close() error {
	return p.WriteCloser.Close()
}

func newTestSFTPClient(t *testing.T) *sftp.Client {
	t.Helper()
	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()

	server, err := sftp.NewServer(pipeReadWriteCloser{Reader: serverR, WriteCloser: serverW})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = server.Serve()
	}()
	client, err := sftp.NewClientPipe(clientR, clientW)
	if err != nil {
		_ = clientR.Close()
		_ = clientW.Close()
		_ = serverR.Close()
		_ = serverW.Close()
		_ = server.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientW.Close()
		_ = serverR.Close()
		_ = serverW.Close()
		_ = clientR.Close()
		_ = server.Close()
		_ = client.Close()
	})
	return client
}

func TestSFTPSingleFileUploadAndDownloadWithWhenChanged(t *testing.T) {
	client := newTestSFTPClient(t)
	ctx := context.Background()

	localSrc := filepath.Join(t.TempDir(), "deploy.yaml")
	if err := os.WriteFile(localSrc, []byte("version: 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(localSrc, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	remotePath := filepath.Join(t.TempDir(), "remote", "deploy.yaml")
	info, err := os.Stat(localSrc)
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadFileSFTP(ctx, client, localSrc, remotePath, info, true); err != nil {
		t.Fatal(err)
	}

	// Modify remote file content while keeping size+mtime identical to verify changedOnly skips upload.
	if err := os.WriteFile(remotePath, []byte("sentinel!!\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(remotePath, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := uploadFileSFTP(ctx, client, localSrc, remotePath, info, true); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(remotePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "sentinel!!\n" {
		t.Fatalf("expected changedOnly upload to skip matching file, got %q", got)
	}

	// Update local file and verify upload overwrites remote.
	if err := os.WriteFile(localSrc, []byte("version: 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	newMtime := time.Unix(1_700_000_010, 0)
	if err := os.Chtimes(localSrc, newMtime, newMtime); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(localSrc)
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadFileSFTP(ctx, client, localSrc, remotePath, info, true); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(remotePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "version: 2\n" {
		t.Fatalf("uploaded content = %q, want %q", got, "version: 2\n")
	}

	// Download single file to a nested non-existent path.
	localDst := filepath.Join(t.TempDir(), "backups", "deploy.yaml")
	remoteInfo, err := client.Stat(remotePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := downloadFileSFTP(ctx, client, remotePath, localDst, remoteInfo, true); err != nil {
		t.Fatal(err)
	}
	dl, err := os.ReadFile(localDst)
	if err != nil {
		t.Fatal(err)
	}
	if string(dl) != "version: 2\n" {
		t.Fatalf("downloaded content = %q, want %q", dl, "version: 2\n")
	}
	dlInfo, err := os.Stat(localDst)
	if err != nil {
		t.Fatal(err)
	}
	if dlInfo.ModTime().Unix() != newMtime.Unix() {
		t.Fatalf("downloaded mtime = %d, want %d", dlInfo.ModTime().Unix(), newMtime.Unix())
	}
}

func TestSFTPDirectoryUploadAndDownload(t *testing.T) {
	client := newTestSFTPClient(t)
	ctx := context.Background()

	srcDir := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "one.txt"), []byte("one"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "two.txt"), []byte("two"), 0644); err != nil {
		t.Fatal(err)
	}

	remoteDir := filepath.Join(t.TempDir(), "remote_dir")
	dirInfo, err := os.Stat(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadDirSFTP(ctx, client, srcDir, remoteDir, dirInfo, true); err != nil {
		t.Fatal(err)
	}

	dstDir := filepath.Join(t.TempDir(), "dl_dir")
	remoteInfo, err := client.Stat(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := downloadDirSFTP(ctx, client, remoteDir, dstDir, remoteInfo, true); err != nil {
		t.Fatal(err)
	}

	one, err := os.ReadFile(filepath.Join(dstDir, "one.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(one) != "one" {
		t.Fatalf("one.txt = %q, want %q", one, "one")
	}
	two, err := os.ReadFile(filepath.Join(dstDir, "sub", "two.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(two) != "two" {
		t.Fatalf("sub/two.txt = %q, want %q", two, "two")
	}
}

func TestSFTPDirectoryTransfersExcludeMatchingPathsAndPruneDirectories(t *testing.T) {
	client := newTestSFTPClient(t)
	ctx := context.Background()

	srcDir := filepath.Join(t.TempDir(), "src")
	files := map[string]string{
		"keep.txt":          "keep",
		"drop.secret":       "secret",
		"cache/nested/data": "cached",
		"docs/drop.secret":  "nested secret",
		"docs/readme.txt":   "readme",
	}
	for relativePath, content := range files {
		filePath := filepath.Join(srcDir, filepath.FromSlash(relativePath))
		if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filePath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	matcher, err := newExclusionMatcher([]string{"*.secret", "cache"})
	if err != nil {
		t.Fatal(err)
	}
	remoteDir := filepath.Join(t.TempDir(), "uploaded")
	dirInfo, err := os.Stat(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadDirWithExclusions(ctx, client, srcDir, remoteDir, dirInfo, false, matcher, ""); err != nil {
		t.Fatal(err)
	}
	for _, excluded := range []string{"drop.secret", "cache", "cache/nested/data"} {
		if _, err := os.Stat(filepath.Join(remoteDir, filepath.FromSlash(excluded))); !os.IsNotExist(err) {
			t.Errorf("excluded upload path %q exists or returned unexpected error: %v", excluded, err)
		}
	}
	for _, included := range []string{"keep.txt", "docs/drop.secret", "docs/readme.txt"} {
		if _, err := os.Stat(filepath.Join(remoteDir, filepath.FromSlash(included))); err != nil {
			t.Errorf("included upload path %q missing: %v", included, err)
		}
	}

	downloadDir := filepath.Join(t.TempDir(), "downloaded")
	remoteInfo, err := client.Stat(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	downloadMatcher, err := newExclusionMatcher([]string{"docs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := downloadDirWithExclusions(ctx, client, remoteDir, downloadDir, remoteInfo, false, downloadMatcher, ""); err != nil {
		t.Fatal(err)
	}
	for _, excluded := range []string{"docs", "docs/readme.txt"} {
		if _, err := os.Stat(filepath.Join(downloadDir, filepath.FromSlash(excluded))); !os.IsNotExist(err) {
			t.Errorf("excluded download path %q exists or returned unexpected error: %v", excluded, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(downloadDir, "keep.txt")); err != nil || string(got) != "keep" {
		t.Errorf("downloaded non-excluded file = %q, %v; want %q", got, err, "keep")
	}
}

func TestExclusionMatcherRejectsInvalidPattern(t *testing.T) {
	if _, err := newExclusionMatcher([]string{"["}); err == nil {
		t.Fatal("newExclusionMatcher accepted an invalid pattern")
	}
}
