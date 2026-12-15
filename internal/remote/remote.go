package remote

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Config identifies a password-authenticated SSH endpoint.
type Config struct {
	Host, User, Password string
	Port                 int
}

// Client is a verified SSH connection. Close it when finished.
type Client struct {
	conn *ssh.Client
}

// Result contains command output and the remote process exit code.
type Result struct {
	Stdout, Stderr string
	ExitCode       int
}

// Dial opens an SSH connection and validates its host key against OpenSSH known_hosts.
func Dial(config Config) (*Client, error) {
	if config.Host == "" || config.User == "" {
		return nil, errors.New("SSH host and user are required")
	}
	if config.Port == 0 {
		config.Port = 22
	}
	if config.Port < 1 || config.Port > 65535 {
		return nil, fmt.Errorf("invalid SSH port %d", config.Port)
	}
	knownHostsPath, err := knownHostsFile()
	if err != nil {
		return nil, err
	}
	hostKeyCallback, err := knownhosts.New(knownHostsPath)
	if err != nil {
		return nil, fmt.Errorf("load known_hosts: %w", err)
	}
	address := net.JoinHostPort(config.Host, strconv.Itoa(config.Port))
	sshConfig := &ssh.ClientConfig{
		User:            config.User,
		Auth:            []ssh.AuthMethod{ssh.Password(config.Password)},
		HostKeyCallback: hostKeyCallback,
		Timeout:         15 * time.Second,
	}
	conn, err := ssh.Dial("tcp", address, sshConfig)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", address, err)
	}
	return &Client{conn: conn}, nil
}

func knownHostsFile() (string, error) {
	if p := os.Getenv("SSH_KNOWN_HOSTS"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ssh", "known_hosts"), nil
}

// Close closes the SSH connection.
func (c *Client) Close() error { return c.conn.Close() }

// Run executes a remote shell command and captures stdout, stderr, and its exit status.
func (c *Client) Run(ctx context.Context, command string) (Result, error) {
	return c.run(ctx, command, nil)
}

// RunScript feeds a Bash script to a non-interactive remote Bash process.
func (c *Client) RunScript(ctx context.Context, script string) (Result, error) {
	return c.run(ctx, "bash -s", strings.NewReader(script))
}

// RunWithInput executes a remote command with input streamed to its stdin.
func (c *Client) RunWithInput(ctx context.Context, command string, input io.Reader) (Result, error) {
	return c.run(ctx, command, input)
}

func (c *Client) run(ctx context.Context, command string, input io.Reader) (Result, error) {
	var result Result
	session, err := c.conn.NewSession()
	if err != nil {
		return result, err
	}
	defer session.Close()
	var stdout, stderr bytes.Buffer
	session.Stdout, session.Stderr, session.Stdin = &stdout, &stderr, input
	if err := session.Start(command); err != nil {
		return result, err
	}
	done := make(chan error, 1)
	go func() { done <- session.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = session.Close()
		<-done
		return Result{Stdout: stdout.String(), Stderr: stderr.String()}, ctx.Err()
	}
	result.Stdout, result.Stderr = stdout.String(), stderr.String()
	if err == nil {
		return result, nil
	}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		result.ExitCode = exitErr.ExitStatus()
		return result, nil
	}
	return result, err
}

// TransferOptions controls recursive file transfers.
type TransferOptions struct {
	// Progress is called after each regular file transfer.
	Progress func(path string)
	// ByteProgress is called with cumulative archive bytes transferred.
	ByteProgress func(bytes int64)
	// Exclude contains filepath.Match patterns matched against paths relative to
	// the transfer root, using slash separators. Matching directories are pruned.
	Exclude []string
}

// Upload copies a local file or directory to the remote host.
func (c *Client) Upload(ctx context.Context, localPath, remotePath string) error {
	return c.UploadWithOptions(ctx, localPath, remotePath, TransferOptions{})
}

// UploadWithOptions streams directories as tar archives over SSH and uploads individual files over SFTP.
func (c *Client) UploadWithOptions(ctx context.Context, localPath, remotePath string, options TransferOptions) error {
	matcher, err := newExclusionMatcher(options.Exclude)
	if err != nil {
		return err
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	remotePath = path.Clean(remotePath)
	if info.IsDir() {
		return c.uploadDirectoryArchive(ctx, localPath, remotePath, matcher, options.ByteProgress)
	}
	if matcher.matches(filepath.Base(localPath)) {
		return nil
	}
	client, cleanup, err := c.newSFTP(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	if err = uploadFileSFTP(ctx, client, localPath, remotePath, info); err == nil && options.Progress != nil {
		options.Progress(filepath.Base(localPath))
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Download copies remote directories as tar streams over SSH and individual files over SFTP.
func (c *Client) Download(ctx context.Context, remotePath, localPath string) error {
	return c.DownloadWithOptions(ctx, remotePath, localPath, TransferOptions{})
}

// DownloadWithOptions downloads directories as tar streams and individual files over SFTP.
func (c *Client) DownloadWithOptions(ctx context.Context, remotePath, localPath string, options TransferOptions) error {
	matcher, err := newExclusionMatcher(options.Exclude)
	if err != nil {
		return err
	}
	remotePath = path.Clean(remotePath)
	kind, err := c.Run(ctx, "if [ -d "+shellQuote(remotePath)+" ]; then printf directory; elif [ -f "+shellQuote(remotePath)+" ]; then printf file; else exit 1; fi")
	if err != nil {
		return err
	}
	if kind.ExitCode != 0 {
		return fmt.Errorf("remote path does not exist or is not a regular file or directory: %s", remotePath)
	}
	if strings.TrimSpace(kind.Stdout) == "directory" {
		return c.downloadDirectoryArchive(ctx, remotePath, localPath, matcher, options.Progress, options.ByteProgress)
	}
	if strings.TrimSpace(kind.Stdout) != "file" {
		return fmt.Errorf("could not determine remote path type: %s", remotePath)
	}
	if matcher.matches(path.Base(remotePath)) {
		return nil
	}
	client, cleanup, err := c.newSFTP(ctx)
	if err != nil {
		return err
	}
	defer cleanup()
	info, err := client.Stat(remotePath)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if info.IsDir() {
		return c.downloadDirectoryArchive(ctx, remotePath, localPath, matcher, options.Progress, options.ByteProgress)
	}
	if err := downloadFileSFTP(ctx, client, remotePath, localPath, info); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if options.Progress != nil {
		options.Progress(path.Base(remotePath))
	}
	return nil
}

func (c *Client) downloadDirectoryArchive(ctx context.Context, remoteDir, localDir string, excludes exclusionMatcher, fileProgress func(string), byteProgress func(int64)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	session, err := c.conn.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	var stderr bytes.Buffer
	session.Stderr = &stderr
	stdout, err := session.StdoutPipe()
	if err != nil {
		return err
	}
	command := "tar -cf - -C " + shellQuote(remoteDir) + " ."
	if err := session.Start(command); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()

	counter := &archiveProgressReader{reader: stdout, progress: byteProgress}
	err = extractDirectoryTar(ctx, tar.NewReader(counter), localDir, excludes, fileProgress)
	if err != nil {
		_ = session.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("extract downloaded archive: %w", err)
	}
	if err := session.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if exitErr, ok := err.(*ssh.ExitError); ok {
			return fmt.Errorf("remote tar archive exited with status %d: %s", exitErr.ExitStatus(), strings.TrimSpace(stderr.String()))
		}
		return fmt.Errorf("remote tar archive: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	counter.flushProgress()
	return nil
}

const archiveProgressInterval int64 = 4 << 20

type archiveProgressReader struct {
	reader   io.Reader
	progress func(int64)
	read     int64
	reported int64
}

func (r *archiveProgressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += int64(n)
	if r.progress != nil && r.read-r.reported >= archiveProgressInterval {
		r.reported = r.read
		r.progress(r.read)
	}
	return n, err
}

func (r *archiveProgressReader) flushProgress() {
	if r.progress != nil && r.read != r.reported {
		r.reported = r.read
		r.progress(r.read)
	}
}

func extractDirectoryTar(ctx context.Context, reader *tar.Reader, destination string, excludes exclusionMatcher, fileProgress func(string)) error {
	root, err := filepath.Abs(destination)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return err
	}
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return fmt.Errorf("download destination is not a real directory: %s", destination)
	}
	excludedDirs := make(map[string]bool)
	var directories []struct {
		name   string
		header tar.Header
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name, err := safeArchiveName(header.Name)
		if err != nil {
			return err
		}
		if name == "." {
			if header.Typeflag == tar.TypeDir {
				directories = append(directories, struct {
					name   string
					header tar.Header
				}{name, *header})
			}
			continue
		}
		if archivePathExcluded(name, excludes, excludedDirs) {
			if header.Typeflag == tar.TypeDir {
				excludedDirs[name] = true
			}
			continue
		}
		if err := ensureArchiveParents(root, name); err != nil {
			return err
		}
		target := filepath.Join(root, filepath.FromSlash(name))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := makeArchiveDirectory(target); err != nil {
				return err
			}
			directories = append(directories, struct {
				name   string
				header tar.Header
			}{name, *header})
		case tar.TypeReg, tar.TypeRegA:
			if err := extractArchiveFile(reader, target, header); err != nil {
				return err
			}
			if fileProgress != nil {
				fileProgress(name)
			}
		case tar.TypeSymlink:
			if err := extractArchiveSymlink(target, name, header.Linkname); err != nil {
				return err
			}
		case tar.TypeLink:
			linkName, err := safeArchiveName(header.Linkname)
			if err != nil || linkName == "." {
				return fmt.Errorf("unsafe archive hard link %q", header.Linkname)
			}
			if err := ensureArchiveParents(root, linkName); err != nil {
				return err
			}
			if err := extractArchiveHardlink(root, target, linkName); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported archive entry type %d for %s", header.Typeflag, name)
		}
	}
	for i := len(directories) - 1; i >= 0; i-- {
		entry := directories[i]
		dir := root
		if entry.name != "." {
			dir = filepath.Join(root, filepath.FromSlash(entry.name))
		}
		if err := os.Chmod(dir, os.FileMode(entry.header.Mode)&0777); err != nil {
			return err
		}
		if !entry.header.ModTime.IsZero() {
			if err := os.Chtimes(dir, entry.header.ModTime, entry.header.ModTime); err != nil {
				return err
			}
		}
	}
	return nil
}

func safeArchiveName(name string) (string, error) {
	for strings.HasPrefix(name, "./") {
		name = strings.TrimPrefix(name, "./")
	}
	if path.IsAbs(name) {
		return "", fmt.Errorf("unsafe absolute archive path %q", name)
	}
	name = path.Clean(name)
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	return name, nil
}

func archivePathExcluded(name string, excludes exclusionMatcher, excludedDirs map[string]bool) bool {
	for dir := range excludedDirs {
		if name == dir || strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return excludes.matches(name)
}

func ensureArchiveParents(root, name string) error {
	parent := path.Dir(name)
	if parent == "." {
		return nil
	}
	current := root
	for _, component := range strings.Split(parent, "/") {
		current = filepath.Join(current, filepath.FromSlash(component))
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(current, 0755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("archive path traverses non-directory %s", current)
		}
	}
	return nil
}

func makeArchiveDirectory(target string) error {
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return os.Mkdir(target, 0755)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("archive directory conflicts with existing path %s", target)
	}
	return nil
}

func extractArchiveFile(reader *tar.Reader, target string, header *tar.Header) error {
	if info, err := os.Lstat(target); err == nil && info.IsDir() {
		return fmt.Errorf("archive file conflicts with directory %s", target)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(target), ".sshmanager-archive-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	defer os.Remove(temp)
	_, copyErr := io.Copy(file, reader)
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Chmod(temp, os.FileMode(header.Mode)&0777); err != nil {
		return err
	}
	if !header.ModTime.IsZero() {
		if err := os.Chtimes(temp, header.ModTime, header.ModTime); err != nil {
			return err
		}
	}
	return os.Rename(temp, target)
}

func extractArchiveSymlink(target string, name, link string) error {
	if path.IsAbs(link) || !filepath.IsLocal(filepath.FromSlash(path.Clean(path.Join(path.Dir(name), link)))) {
		return fmt.Errorf("unsafe archive symlink %q -> %q", name, link)
	}
	if info, err := os.Lstat(target); err == nil {
		if info.IsDir() {
			return fmt.Errorf("archive symlink conflicts with directory %s", target)
		}
		if err := os.Remove(target); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(link, target)
}

func extractArchiveHardlink(root, target, name string) error {
	source := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("archive hard link target is not a regular file: %s", name)
	}
	if existing, err := os.Lstat(target); err == nil {
		if existing.IsDir() {
			return fmt.Errorf("archive hard link conflicts with directory %s", target)
		}
		if err := os.Remove(target); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Link(source, target)
}

func (c *Client) uploadDirectoryArchive(ctx context.Context, localDir, remoteDir string, excludes exclusionMatcher, progress func(int64)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	session, err := c.conn.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	var stderr bytes.Buffer
	session.Stderr = &stderr
	stdin, err := session.StdinPipe()
	if err != nil {
		return err
	}
	command := "mkdir -p -- " + shellQuote(remoteDir) + " && tar -xf - -C " + shellQuote(remoteDir)
	if err := session.Start(command); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()

	counter := &archiveProgressWriter{writer: stdin, progress: progress}
	tarWriter := tar.NewWriter(counter)
	writeErr := writeDirectoryTar(ctx, tarWriter, localDir, "", excludes)
	closeTarErr := tarWriter.Close()
	closeInputErr := stdin.Close()
	if writeErr == nil {
		writeErr = closeTarErr
	}
	if writeErr == nil {
		writeErr = closeInputErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if writeErr != nil {
		_ = session.Close()
		return fmt.Errorf("stream local archive: %w", writeErr)
	}
	if err := session.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if exitErr, ok := err.(*ssh.ExitError); ok {
			return fmt.Errorf("remote tar extraction exited with status %d: %s", exitErr.ExitStatus(), strings.TrimSpace(stderr.String()))
		}
		return fmt.Errorf("remote tar extraction: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	counter.flushProgress()
	return nil
}

type archiveProgressWriter struct {
	writer   io.Writer
	progress func(int64)
	written  int64
	reported int64
}

func (w *archiveProgressWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.written += int64(n)
	if w.progress != nil && w.written-w.reported >= archiveProgressInterval {
		w.reported = w.written
		w.progress(w.written)
	}
	return n, err
}

func (w *archiveProgressWriter) flushProgress() {
	if w.progress != nil && w.written != w.reported {
		w.reported = w.written
		w.progress(w.written)
	}
}

func writeDirectoryTar(ctx context.Context, writer *tar.Writer, root, relativeDir string, excludes exclusionMatcher) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(relativeDir)))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		relative := entry.Name()
		if relativeDir != "" {
			relative = path.Join(relativeDir, entry.Name())
		}
		if excludes.matches(relative) {
			continue
		}
		localPath := filepath.Join(root, filepath.FromSlash(relative))
		info, err := os.Lstat(localPath)
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			link, err = os.Readlink(localPath)
			if err != nil {
				return err
			}
		} else if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type in archive: %s", relative)
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(relative)
		if info.IsDir() {
			header.Name += "/"
		}
		if err := writer.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			if err := writeDirectoryTar(ctx, writer, root, relative, excludes); err != nil {
				return err
			}
		} else if info.Mode().IsRegular() {
			file, err := os.Open(localPath)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(writer, file)
			closeErr := file.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
	}
	return nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (c *Client) newSFTP(ctx context.Context) (*sftp.Client, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	client, err := sftp.NewClient(c.conn, sftp.UseConcurrentWrites(true))
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
	})
	cleanup := func() {
		stop()
		_ = client.Close()
	}
	return client, cleanup, nil
}

type exclusionMatcher []string

func newExclusionMatcher(patterns []string) (exclusionMatcher, error) {
	for _, pattern := range patterns {
		if _, err := filepath.Match(filepath.FromSlash(pattern), ""); err != nil {
			return nil, fmt.Errorf("invalid exclude pattern %q: %w", pattern, err)
		}
	}
	return exclusionMatcher(patterns), nil
}

func (m exclusionMatcher) matches(relativePath string) bool {
	if len(m) == 0 {
		return false
	}
	relativePath = filepath.FromSlash(relativePath)
	for _, pattern := range m {
		matched, _ := filepath.Match(filepath.FromSlash(pattern), relativePath)
		if matched {
			return true
		}
	}
	return false
}

func uploadFileSFTP(ctx context.Context, client *sftp.Client, localPath, remotePath string, localInfo os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target := remotePath
	if info, err := client.Stat(remotePath); err == nil && info.IsDir() {
		target = path.Join(remotePath, filepath.Base(localPath))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if dir := path.Dir(target); dir != "." && dir != "/" {
		if err := client.MkdirAll(dir); err != nil {
			return err
		}
	}
	return uploadRegularFileSFTP(client, localPath, target, localInfo)
}

func uploadRegularFileSFTP(client *sftp.Client, localPath, remotePath string, localInfo os.FileInfo) error {
	src, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := client.Create(remotePath)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	if copyErr != nil {
		// Concurrent writes can complete out of order after one request fails.
		// Clear the partial file before closing it.
		truncateErr := dst.Truncate(0)
		closeErr := dst.Close()
		return errors.Join(copyErr, truncateErr, closeErr)
	}
	closeErr := dst.Close()
	if closeErr != nil {
		return closeErr
	}
	if err := client.Chmod(remotePath, localInfo.Mode().Perm()); err != nil {
		return err
	}
	return client.Chtimes(remotePath, localInfo.ModTime(), localInfo.ModTime())
}

func downloadDirSFTP(ctx context.Context, client *sftp.Client, remoteDir, localDir string, dirInfo os.FileInfo) error {
	return downloadDirWithExclusions(ctx, client, remoteDir, localDir, dirInfo, nil, "", nil)
}

func downloadDirWithExclusions(ctx context.Context, client *sftp.Client, remoteDir, localDir string, dirInfo os.FileInfo, excludes exclusionMatcher, relativeDir string, progress func(string)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if info, err := os.Stat(localDir); err == nil && !info.IsDir() {
		return fmt.Errorf("cannot download a directory to a non-directory path: %s", localDir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(localDir, 0755); err != nil {
		return err
	}
	entries, err := client.ReadDir(remoteDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		rp := path.Join(remoteDir, entry.Name())
		lp := filepath.Join(localDir, entry.Name())
		relativePath := entry.Name()
		if relativeDir != "" {
			relativePath = path.Join(relativeDir, entry.Name())
		}
		if excludes.matches(relativePath) {
			continue
		}
		if entry.IsDir() {
			if err := downloadDirWithExclusions(ctx, client, rp, lp, entry, excludes, relativePath, progress); err != nil {
				return err
			}
			continue
		}
		if err := downloadRegularFileSFTP(client, rp, lp, entry); err != nil {
			return err
		}
		if progress != nil {
			progress(relativePath)
		}
	}
	return os.Chtimes(localDir, dirInfo.ModTime(), dirInfo.ModTime())
}

func downloadFileSFTP(ctx context.Context, client *sftp.Client, remotePath, localPath string, remoteInfo os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target := localPath
	if info, err := os.Stat(localPath); err == nil && info.IsDir() {
		target = filepath.Join(localPath, path.Base(remotePath))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	return downloadRegularFileSFTP(client, remotePath, target, remoteInfo)
}

func downloadRegularFileSFTP(client *sftp.Client, remotePath, localPath string, remoteInfo os.FileInfo) error {
	src, err := client.Open(remotePath)
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(localPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, remoteInfo.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chtimes(localPath, remoteInfo.ModTime(), remoteInfo.ModTime())
}
