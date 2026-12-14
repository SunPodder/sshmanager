package remote

import (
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
	// ChangedOnly skips regular files whose size and modification time match.
	ChangedOnly bool
	// Exclude contains filepath.Match patterns matched against paths relative to
	// the transfer root, using slash separators. Matching directories are pruned.
	Exclude []string
}

// Upload recursively copies a local file or directory to the remote host over SFTP.
// changedOnly skips regular files whose remote size and modification time match.
func (c *Client) Upload(ctx context.Context, localPath, remotePath string, changedOnly bool) error {
	return c.UploadWithOptions(ctx, localPath, remotePath, TransferOptions{ChangedOnly: changedOnly})
}

// UploadWithOptions recursively copies a local file or directory to the remote host over SFTP.
func (c *Client) UploadWithOptions(ctx context.Context, localPath, remotePath string, options TransferOptions) error {
	matcher, err := newExclusionMatcher(options.Exclude)
	if err != nil {
		return err
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	client, cleanup, err := c.newSFTP(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	remotePath = path.Clean(remotePath)
	if info.IsDir() {
		err = uploadDirWithExclusions(ctx, client, localPath, remotePath, info, options.ChangedOnly, matcher, "")
	} else if !matcher.matches(filepath.Base(localPath)) {
		err = uploadFileSFTP(ctx, client, localPath, remotePath, info, options.ChangedOnly)
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Download recursively copies a remote file or directory from the remote host over SFTP.
// changedOnly skips regular files whose local size and modification time match.
func (c *Client) Download(ctx context.Context, remotePath, localPath string, changedOnly bool) error {
	return c.DownloadWithOptions(ctx, remotePath, localPath, TransferOptions{ChangedOnly: changedOnly})
}

// DownloadWithOptions recursively copies a remote file or directory from the remote host over SFTP.
func (c *Client) DownloadWithOptions(ctx context.Context, remotePath, localPath string, options TransferOptions) error {
	matcher, err := newExclusionMatcher(options.Exclude)
	if err != nil {
		return err
	}
	client, cleanup, err := c.newSFTP(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	remotePath = path.Clean(remotePath)
	info, err := client.Stat(remotePath)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if info.IsDir() {
		err = downloadDirWithExclusions(ctx, client, remotePath, localPath, info, options.ChangedOnly, matcher, "")
	} else if !matcher.matches(path.Base(remotePath)) {
		err = downloadFileSFTP(ctx, client, remotePath, localPath, info, options.ChangedOnly)
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (c *Client) newSFTP(ctx context.Context) (*sftp.Client, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	client, err := sftp.NewClient(c.conn)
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

func fileMatches(a, b os.FileInfo) bool {
	return !a.IsDir() && !b.IsDir() && a.Size() == b.Size() && a.ModTime().Unix() == b.ModTime().Unix()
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

func uploadDirSFTP(ctx context.Context, client *sftp.Client, localDir, remoteDir string, dirInfo os.FileInfo, changedOnly bool) error {
	return uploadDirWithExclusions(ctx, client, localDir, remoteDir, dirInfo, changedOnly, nil, "")
}

func uploadDirWithExclusions(ctx context.Context, client *sftp.Client, localDir, remoteDir string, dirInfo os.FileInfo, changedOnly bool, excludes exclusionMatcher, relativeDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if info, err := client.Stat(remoteDir); err == nil && !info.IsDir() {
		return fmt.Errorf("cannot upload a directory to a non-directory path: %s", remoteDir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := client.MkdirAll(remoteDir); err != nil {
		return err
	}
	entries, err := os.ReadDir(localDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		lp := filepath.Join(localDir, entry.Name())
		rp := path.Join(remoteDir, entry.Name())
		relativePath := entry.Name()
		if relativeDir != "" {
			relativePath = path.Join(relativeDir, entry.Name())
		}
		if excludes.matches(relativePath) {
			continue
		}
		info, err := os.Stat(lp)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := uploadDirWithExclusions(ctx, client, lp, rp, info, changedOnly, excludes, relativePath); err != nil {
				return err
			}
			continue
		}
		if err := uploadRegularFileSFTP(client, lp, rp, info, changedOnly); err != nil {
			return err
		}
	}
	return client.Chtimes(remoteDir, dirInfo.ModTime(), dirInfo.ModTime())
}

func uploadFileSFTP(ctx context.Context, client *sftp.Client, localPath, remotePath string, localInfo os.FileInfo, changedOnly bool) error {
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
	return uploadRegularFileSFTP(client, localPath, target, localInfo, changedOnly)
}

func uploadRegularFileSFTP(client *sftp.Client, localPath, remotePath string, localInfo os.FileInfo, changedOnly bool) error {
	if changedOnly {
		if remoteInfo, err := client.Stat(remotePath); err == nil && fileMatches(localInfo, remoteInfo) {
			return nil
		}
	}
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
	closeErr := dst.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := client.Chmod(remotePath, localInfo.Mode().Perm()); err != nil {
		return err
	}
	return client.Chtimes(remotePath, localInfo.ModTime(), localInfo.ModTime())
}

func downloadDirSFTP(ctx context.Context, client *sftp.Client, remoteDir, localDir string, dirInfo os.FileInfo, changedOnly bool) error {
	return downloadDirWithExclusions(ctx, client, remoteDir, localDir, dirInfo, changedOnly, nil, "")
}

func downloadDirWithExclusions(ctx context.Context, client *sftp.Client, remoteDir, localDir string, dirInfo os.FileInfo, changedOnly bool, excludes exclusionMatcher, relativeDir string) error {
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
			if err := downloadDirWithExclusions(ctx, client, rp, lp, entry, changedOnly, excludes, relativePath); err != nil {
				return err
			}
			continue
		}
		if err := downloadRegularFileSFTP(client, rp, lp, entry, changedOnly); err != nil {
			return err
		}
	}
	return os.Chtimes(localDir, dirInfo.ModTime(), dirInfo.ModTime())
}

func downloadFileSFTP(ctx context.Context, client *sftp.Client, remotePath, localPath string, remoteInfo os.FileInfo, changedOnly bool) error {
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
	return downloadRegularFileSFTP(client, remotePath, target, remoteInfo, changedOnly)
}

func downloadRegularFileSFTP(client *sftp.Client, remotePath, localPath string, remoteInfo os.FileInfo, changedOnly bool) error {
	if changedOnly {
		if localInfo, err := os.Stat(localPath); err == nil && fileMatches(localInfo, remoteInfo) {
			return nil
		}
	}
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
