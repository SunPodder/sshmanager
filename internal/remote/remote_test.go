package remote

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type pipeReadWriteCloser struct {
	io.Reader
	io.WriteCloser
}

func (p pipeReadWriteCloser) Close() error {
	return p.WriteCloser.Close()
}

func newTestSSHClient(t *testing.T) *Client {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	serverConfig := &ssh.ServerConfig{NoClientAuth: true}
	serverConfig.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		serverConn, err := listener.Accept()
		if err != nil {
			return
		}
		defer listener.Close()
		connection, channels, requests, err := ssh.NewServerConn(serverConn, serverConfig)
		if err != nil {
			return
		}
		defer connection.Close()
		go ssh.DiscardRequests(requests)
		for channel := range channels {
			if channel.ChannelType() != "session" {
				_ = channel.Reject(ssh.UnknownChannelType, "unsupported")
				continue
			}
			go func(channel ssh.NewChannel) {
				ch, reqs, err := channel.Accept()
				if err != nil {
					return
				}
				for request := range reqs {
					if request.Type != "exec" {
						_ = request.Reply(false, nil)
						continue
					}
					var payload struct{ Command string }
					if err := ssh.Unmarshal(request.Payload, &payload); err != nil {
						_ = request.Reply(false, nil)
						return
					}
					_ = request.Reply(true, nil)
					cmd := exec.Command("sh", "-c", payload.Command)
					cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
					err := cmd.Run()
					status := uint32(0)
					if err != nil {
						status = 1
						if exitErr, ok := err.(*exec.ExitError); ok {
							status = uint32(exitErr.ExitCode())
						}
					}
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
					_ = ch.Close()
					return
				}
			}(channel)
		}
	}()
	clientConn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	connection, channels, requests, err := ssh.NewClientConn(clientConn, "test", &ssh.ClientConfig{
		User:            "test",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{conn: ssh.NewClient(connection, channels, requests)}
	t.Cleanup(func() {
		_ = client.Close()
		<-serverDone
	})
	return client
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
	client, err := sftp.NewClientPipe(clientR, clientW, sftp.UseConcurrentWrites(true))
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

func TestDirectoryUploadStreamsArchiveAndExcludesPaths(t *testing.T) {
	client := newTestSSHClient(t)
	source := filepath.Join(t.TempDir(), "source")
	if err := os.MkdirAll(filepath.Join(source, "cache", "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(source, "pages"), 0755); err != nil {
		t.Fatal(err)
	}
	want := []byte("page bundle")
	if err := os.WriteFile(filepath.Join(source, "pages", "index.js"), want, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "cache", "nested", "old.cache"), []byte("excluded"), 0644); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "remote ' tree")
	var progress []int64
	if err := client.UploadWithOptions(context.Background(), source, destination, TransferOptions{
		Exclude: []string{"cache"},
		ByteProgress: func(bytes int64) {
			progress = append(progress, bytes)
		},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "pages", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("uploaded content = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(destination, "cache")); !os.IsNotExist(err) {
		t.Fatalf("excluded cache path exists or stat error = %v", err)
	}
	if len(progress) == 0 || progress[len(progress)-1] <= 0 {
		t.Fatalf("archive byte progress = %v, want positive final count", progress)
	}
}

func TestDirectoryDownloadStreamsArchiveAndExcludesPaths(t *testing.T) {
	client := newTestSSHClient(t)
	remoteSource := filepath.Join(t.TempDir(), "remote ' media")
	if err := os.MkdirAll(filepath.Join(remoteSource, "cache"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(remoteSource, "photos"), 0755); err != nil {
		t.Fatal(err)
	}
	want := []byte("jpeg image payload")
	if err := os.WriteFile(filepath.Join(remoteSource, "photos", "image.jpeg"), want, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteSource, "cache", "ignored.bin"), []byte("ignored"), 0644); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "downloaded")
	var files []string
	var byteProgress []int64
	if err := client.DownloadWithOptions(context.Background(), remoteSource, destination, TransferOptions{
		Exclude:      []string{"cache"},
		Progress:     func(file string) { files = append(files, file) },
		ByteProgress: func(bytes int64) { byteProgress = append(byteProgress, bytes) },
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "photos", "image.jpeg"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("downloaded content = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(destination, "cache")); !os.IsNotExist(err) {
		t.Fatalf("excluded cache path exists or stat error = %v", err)
	}
	if !reflect.DeepEqual(files, []string{"photos/image.jpeg"}) {
		t.Fatalf("file progress = %v", files)
	}
	if len(byteProgress) == 0 || byteProgress[len(byteProgress)-1] <= 0 {
		t.Fatalf("archive byte progress = %v, want positive final count", byteProgress)
	}
}

func TestExtractDirectoryTarRejectsPathTraversal(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{Name: "../outside.txt", Mode: 0644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	err := extractDirectoryTar(context.Background(), tar.NewReader(&archive), filepath.Join(destination, "target"), nil, nil)
	if err == nil {
		t.Fatal("expected escaping archive path to be rejected")
	}
	if _, err := os.Stat(filepath.Join(destination, "outside.txt")); !os.IsNotExist(err) {
		t.Fatalf("outside path was created or stat error = %v", err)
	}
}

func TestSFTPLargeFileUploadAndDownload(t *testing.T) {
	client := newTestSFTPClient(t)
	payload := bytes.Repeat([]byte("high-latency-transfer-"), 128*1024)
	source := filepath.Join(t.TempDir(), "large.bin")
	if err := os.WriteFile(source, payload, 0644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(t.TempDir(), "uploaded", "large.bin")
	if err := uploadFileSFTP(context.Background(), client, source, remote, info); err != nil {
		t.Fatal(err)
	}

	remoteInfo, err := client.Stat(remote)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "downloaded", "large.bin")
	if err := downloadFileSFTP(context.Background(), client, remote, destination, remoteInfo); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("downloaded %d bytes, want %d bytes", len(got), len(payload))
	}
}

func TestSFTPSingleFileUploadAndDownload(t *testing.T) {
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
	if err := uploadFileSFTP(ctx, client, localSrc, remotePath, info); err != nil {
		t.Fatal(err)
	}

	// Always upload, even when remote size and mtime match.
	if err := os.WriteFile(remotePath, []byte("sentinel!!\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(remotePath, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := uploadFileSFTP(ctx, client, localSrc, remotePath, info); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(remotePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "version: 1\n" {
		t.Fatalf("uploaded content = %q, want %q", got, "version: 1\n")
	}

	// Download single file to a nested non-existent path.
	localDst := filepath.Join(t.TempDir(), "backups", "deploy.yaml")
	remoteInfo, err := client.Stat(remotePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := downloadFileSFTP(ctx, client, remotePath, localDst, remoteInfo); err != nil {
		t.Fatal(err)
	}
	dl, err := os.ReadFile(localDst)
	if err != nil {
		t.Fatal(err)
	}
	if string(dl) != "version: 1\n" {
		t.Fatalf("downloaded content = %q, want %q", dl, "version: 1\n")
	}
	dlInfo, err := os.Stat(localDst)
	if err != nil {
		t.Fatal(err)
	}
	if dlInfo.ModTime().Unix() != mtime.Unix() {
		t.Fatalf("downloaded mtime = %d, want %d", dlInfo.ModTime().Unix(), mtime.Unix())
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
	if err := client.MkdirAll(remoteDir); err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{"one.txt", filepath.Join("sub", "two.txt")} {
		localPath := filepath.Join(srcDir, relative)
		info, err := os.Stat(localPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := uploadFileSFTP(ctx, client, localPath, filepath.Join(remoteDir, relative), info); err != nil {
			t.Fatal(err)
		}
	}

	dstDir := filepath.Join(t.TempDir(), "dl_dir")
	remoteInfo, err := client.Stat(remoteDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := downloadDirSFTP(ctx, client, remoteDir, dstDir, remoteInfo); err != nil {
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

func TestArchiveExcludesMatchingPathsAndPrunesDirectories(t *testing.T) {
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
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writeDirectoryTar(context.Background(), writer, srcDir, "", matcher); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(&archive)
	var names []string
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
	got := strings.Join(names, ",")
	want := "docs/,docs/drop.secret,docs/readme.txt,keep.txt"
	if got != want {
		t.Fatalf("archive entries = %q, want %q", got, want)
	}
}

func TestExclusionMatcherRejectsInvalidPattern(t *testing.T) {
	if _, err := newExclusionMatcher([]string{"["}); err == nil {
		t.Fatal("newExclusionMatcher accepted an invalid pattern")
	}
}
