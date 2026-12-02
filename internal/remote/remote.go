package remote

import (
	"bufio"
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

// Upload recursively copies a local file/directory using the legacy SCP protocol.
// changedOnly skips regular files whose remote size and modification time match.
func (c *Client) Upload(ctx context.Context, localPath, remotePath string, changedOnly bool) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	remotePath = path.Clean(remotePath)
	if info.IsDir() {
		return c.uploadDir(ctx, localPath, remotePath, changedOnly)
	}
	return c.uploadFile(ctx, localPath, remotePath, changedOnly)
}

// Download recursively copies a remote file/directory using the legacy SCP protocol.
func (c *Client) Download(ctx context.Context, remotePath, localPath string, changedOnly bool) error {
	return c.scpDownload(ctx, remotePath, localPath, changedOnly)
}

func (c *Client) uploadDir(ctx context.Context, local, remote string, changed bool) error {
	return c.scpUpload(ctx, remote, func(w *bufio.Writer, r *bufio.Reader) error {
		if err := readAck(r); err != nil {
			return err
		}
		var sendDir func(string, string, string) error
		sendDir = func(dir, dest, name string) error {
			info, err := os.Stat(dir)
			if err != nil {
				return err
			}
			mtime := info.ModTime().Unix()
			if err := writeAll(w, []byte(fmt.Sprintf("T%d 0 %d 0\n", mtime, mtime))); err != nil {
				return err
			}
			if err := readAck(r); err != nil {
				return err
			}
			if err := writeAll(w, []byte("D0755 0 "+name+"\n")); err != nil {
				return err
			}
			if err := readAck(r); err != nil {
				return err
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				lp := filepath.Join(dir, entry.Name())
				if entry.IsDir() {
					if err := sendDir(lp, path.Join(dest, entry.Name()), entry.Name()); err != nil {
						return err
					}
				} else {
					if changed {
						matches, err := c.remoteMatches(ctx, path.Join(dest, entry.Name()), lp)
						if err != nil {
							return err
						}
						if matches {
							continue
						}
					}
					if err := sendFileProtocol(w, r, lp, entry.Name()); err != nil {
						return err
					}
				}
			}
			if err := writeAll(w, []byte("E\n")); err != nil {
				return err
			}
			return readAck(r)
		}
		return sendDir(local, remote, filepath.Base(local))
	})
}

func (c *Client) uploadFile(ctx context.Context, local, remote string, changed bool) error {
	if changed {
		matches, err := c.remoteMatches(ctx, remote, local)
		if err != nil {
			return err
		}
		if matches {
			return nil
		}
	}
	return c.scpUpload(ctx, remote, func(w *bufio.Writer, r *bufio.Reader) error {
		if err := readAck(r); err != nil {
			return err
		}
		return sendFileProtocol(w, r, local, filepath.Base(local))
	})
}

func (c *Client) remoteMatches(ctx context.Context, remote, local string) (bool, error) {
	info, err := os.Stat(local)
	if err != nil {
		return false, err
	}
	result, err := c.Run(ctx, "stat -c '%s %Y' -- "+shellQuote(remote)+" 2>/dev/null")
	if err != nil || result.ExitCode != 0 {
		return false, nil
	}
	fields := strings.Fields(result.Stdout)
	if len(fields) != 2 {
		return false, nil
	}
	size, e1 := strconv.ParseInt(fields[0], 10, 64)
	mtime, e2 := strconv.ParseInt(fields[1], 10, 64)
	return e1 == nil && e2 == nil && size == info.Size() && mtime == info.ModTime().Unix(), nil
}

func sendFileProtocol(w *bufio.Writer, r *bufio.Reader, local, name string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	mtime := info.ModTime().Unix()
	if err := writeAll(w, []byte(fmt.Sprintf("T%d 0 %d 0\n", mtime, mtime))); err != nil {
		return err
	}
	if err := readAck(r); err != nil {
		return err
	}
	if err := writeAll(w, []byte(fmt.Sprintf("C0644 %d %s\n", info.Size(), name))); err != nil {
		return err
	}
	if err := readAck(r); err != nil {
		return err
	}
	if _, err := io.CopyN(w, f, info.Size()); err != nil {
		return err
	}
	if err := writeAll(w, []byte{0}); err != nil {
		return err
	}
	return readAck(r)
}

func (c *Client) scpUpload(ctx context.Context, remote string, transfer func(*bufio.Writer, *bufio.Reader) error) error {
	return c.scpSession(ctx, "scp -p -t -- "+shellQuote(remote), transfer)
}

func (c *Client) scpDownload(ctx context.Context, remote, local string, changedOnly bool) error {
	return c.scpSession(ctx, "scp -p -f -- "+shellQuote(remote), func(w *bufio.Writer, r *bufio.Reader) error {
		if err := writeAll(w, []byte{0}); err != nil {
			return err
		}
		return receiveEntries(w, r, local, changedOnly, nil, false)
	})
}

func (c *Client) scpSession(ctx context.Context, command string, transfer func(*bufio.Writer, *bufio.Reader) error) error {
	s, err := c.conn.NewSession()
	if err != nil {
		return err
	}
	defer s.Close()
	in, err := s.StdinPipe()
	if err != nil {
		return err
	}
	out, err := s.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	s.Stderr = &stderr
	if err := s.Start(command); err != nil {
		return err
	}
	r, w := bufio.NewReader(out), bufio.NewWriter(in)
	result := make(chan error, 1)
	go func() { result <- transfer(w, r) }()
	select {
	case err := <-result:
		if err != nil {
			_ = s.Close()
			return err
		}
	case <-ctx.Done():
		_ = s.Close()
		<-result
		return ctx.Err()
	}
	if err := s.Wait(); err != nil {
		return fmt.Errorf("scp: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func receiveEntries(w *bufio.Writer, r *bufio.Reader, local string, changedOnly bool, pending *time.Time, container bool) error {
	if pending == nil {
		pending = new(time.Time)
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		if len(line) == 0 {
			return io.ErrUnexpectedEOF
		}
		if line[0] == 1 || line[0] == 2 {
			return fmt.Errorf("remote scp error: %s", strings.TrimSpace(line[1:]))
		}
		switch line[0] {
		case 0:
			continue
		case 'T':
			fields := strings.Fields(strings.TrimSuffix(line[1:], "\n"))
			if len(fields) != 4 {
				return fmt.Errorf("invalid SCP timestamp record")
			}
			mtime, err := parseSCPTime(fields[0])
			if err != nil {
				return err
			}
			*pending = mtime
			if err := writeAll(w, []byte{0}); err != nil {
				return err
			}
		case 'E':
			if err := writeAll(w, []byte{0}); err != nil {
				return err
			}
			return nil
		case 'D':
			fields := strings.SplitN(strings.TrimSuffix(line[1:], "\n"), " ", 3)
			if len(fields) != 3 {
				return fmt.Errorf("invalid SCP directory record")
			}
			mtime := *pending
			*pending = time.Time{}
			if err := writeAll(w, []byte{0}); err != nil {
				return err
			}
			dir := local
			if container {
				dir = filepath.Join(local, filepath.Base(fields[2]))
			} else if info, err := os.Stat(local); err == nil {
				if !info.IsDir() {
					return fmt.Errorf("cannot download a directory to a non-directory path: %s", local)
				}
				dir = filepath.Join(local, filepath.Base(fields[2]))
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.MkdirAll(dir, 0755); err != nil {
				return err
			}
			if err := receiveEntries(w, r, dir, changedOnly, new(time.Time), true); err != nil {
				return err
			}
			if !mtime.IsZero() {
				if err := os.Chtimes(dir, mtime, mtime); err != nil {
					return err
				}
			}
		case 'C':
			fields := strings.SplitN(strings.TrimSuffix(line[1:], "\n"), " ", 3)
			if len(fields) != 3 {
				return fmt.Errorf("invalid SCP file record")
			}
			size, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil || size < 0 {
				return fmt.Errorf("invalid SCP file size")
			}
			mtime := *pending
			*pending = time.Time{}
			file := local
			if container {
				file = filepath.Join(local, filepath.Base(fields[2]))
			} else if info, err := os.Stat(local); err == nil {
				if info.IsDir() {
					file = filepath.Join(local, filepath.Base(fields[2]))
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				return err
			}
			skip := false
			if changedOnly && !mtime.IsZero() {
				if info, err := os.Stat(file); err == nil {
					skip = info.Size() == size && info.ModTime().Unix() == mtime.Unix()
				}
			}
			var f *os.File
			if !skip {
				f, err = os.Create(file)
				if err != nil {
					return err
				}
			}
			if err := writeAll(w, []byte{0}); err != nil {
				if f != nil {
					f.Close()
				}
				return err
			}
			destination := io.Writer(io.Discard)
			if f != nil {
				destination = f
			}
			_, copyErr := io.CopyN(destination, r, size)
			var closeErr error
			if f != nil {
				closeErr = f.Close()
			}
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			ack, err := r.ReadByte()
			if err != nil {
				return err
			}
			if ack != 0 {
				return fmt.Errorf("SCP file transfer rejected")
			}
			if f != nil && !mtime.IsZero() {
				if err := os.Chtimes(file, mtime, mtime); err != nil {
					return err
				}
			}
			if err := writeAll(w, []byte{0}); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected SCP record %q", line[0])
		}
	}
}

func parseSCPTime(value string) (time.Time, error) {
	parts := strings.SplitN(value, ".", 2)
	seconds, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid SCP timestamp")
	}
	var nanos int64
	if len(parts) == 2 {
		fraction := parts[1]
		if len(fraction) > 9 {
			fraction = fraction[:9]
		}
		fraction += strings.Repeat("0", 9-len(fraction))
		nanos, err = strconv.ParseInt(fraction, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid SCP timestamp")
		}
	}
	return time.Unix(seconds, nanos), nil
}

func readAck(r *bufio.Reader) error {
	b, err := r.ReadByte()
	if err != nil {
		return err
	}
	if b == 0 {
		return nil
	}
	line, _ := r.ReadString('\n')
	return fmt.Errorf("SCP rejected transfer: %s", strings.TrimSpace(line))
}
func writeAll(w *bufio.Writer, p []byte) error {
	if _, err := w.Write(p); err != nil {
		return err
	}
	return w.Flush()
}
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
