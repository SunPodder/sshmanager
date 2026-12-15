package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
	"sshmanager/internal/config"
	"sshmanager/internal/recipe"
	"sshmanager/internal/remote"
	"sshmanager/internal/terminalssh"
)

type commandExitError int

func (e commandExitError) Error() string {
	return fmt.Sprintf("remote command exited with status %d", int(e))
}
func (e commandExitError) ExitCode() int { return int(e) }

type remoteRunner struct{ client *remote.Client }

func (r remoteRunner) Run(ctx context.Context, command string) (recipe.Result, error) {
	result, err := r.client.Run(ctx, command)
	return recipe.Result{Stdout: result.Stdout, Stderr: result.Stderr, ExitCode: result.ExitCode}, err
}

func execScript(args []string, input io.Reader, inputIsTerminal bool) (string, error) {
	var script string
	switch {
	case len(args) == 1:
		if inputIsTerminal {
			return "", errors.New("provide a Bash script after -- or pipe a script to sshmanager exec")
		}
		data, err := io.ReadAll(input)
		if err != nil {
			return "", err
		}
		script = string(data)
	case len(args) >= 3 && args[1] == "--":
		script = strings.Join(args[2:], " ")
	default:
		return "", errors.New("usage: sshmanager exec <alias-or-ip> [-- <bash-script>] (or pipe a script on stdin)")
	}
	if strings.TrimSpace(script) == "" {
		return "", errors.New("exec requires a non-empty Bash script")
	}
	return script, nil
}

const usage = `Usage: sshmanager <command> [arguments]

Commands:
  list                                      List saved servers
  dump [alias-or-ip]                        Dump server data as JSON (includes passwords)
  add --alias A --ip HOST --user USER       Add a server
  remove <alias-or-ip>                      Remove a server
  connect <alias-or-ip>                    Open an interactive SSH session
  exec <alias-or-ip> [-- <script>]          Run a remote Bash script
  pipe <alias-or-ip> <remote-command>       Stream stdin bytes to a remote command
  sync <alias-or-ip> <upload|download> <from> <to> [--exclude <pattern> ...]
                                            Stream directories as tar over SSH; single files use SFTP
  recipe <alias-or-ip> <recipe.yaml>        Run a YAML recipe
  help [command]                            Show help

Directory uploads stream a tar archive over SSH and extract it remotely; single-file uploads and downloads use SFTP.
Use --exclude <pattern> (repeatable) to omit paths relative to the sync root; patterns use filepath.Match syntax, and matching directories are pruned. In recipes, set exclude: [<pattern>, ...].
For upload, from is local and to is remote; for download, from is remote and to is local.
`

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, err := io.WriteString(stdout, usage)
		return err
	}
	path, err := config.Path()
	if err != nil {
		return err
	}
	servers, err := config.Load(path)
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		for _, server := range servers {
			fmt.Fprintf(stdout, "%-20s %-24s %s\n", server.Alias, server.User, config.Endpoint(server))
		}
		return nil
	case "dump":
		if len(args) > 2 {
			return errors.New("usage: sshmanager dump [alias-or-ip]")
		}
		data := any(servers)
		if len(args) == 2 {
			server, err := config.Find(servers, args[1])
			if err != nil {
				return err
			}
			data = server
		}
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(data)
	case "add":
		fs := flag.NewFlagSet("add", flag.ContinueOnError)
		fs.SetOutput(stderr)
		alias := fs.String("alias", "", "alias")
		ip := fs.String("ip", "", "hostname or IP")
		user := fs.String("user", "", "SSH user")
		pass := fs.String("password", "", "SSH password")
		port := fs.Int("port", 22, "SSH port")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *alias == "" || *ip == "" || *user == "" {
			return errors.New("add requires --alias, --ip, and --user")
		}
		if *pass == "" {
			fmt.Fprint(stderr, "SSH password: ")
			b, e := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(stderr)
			if e != nil {
				return e
			}
			*pass = string(b)
		}
		for _, s := range servers {
			if s.Alias == *alias || s.IP == *ip {
				return fmt.Errorf("alias or IP already exists: %s", *alias)
			}
		}
		servers = append(servers, config.Server{Alias: *alias, IP: *ip, User: *user, Password: *pass, Port: *port})
		return config.Save(path, servers)
	case "remove":
		if len(args) < 2 {
			return errors.New("remove requires an alias or IP")
		}
		out := make([]config.Server, 0, len(servers))
		found := false
		for _, s := range servers {
			if s.Alias == args[1] || s.IP == args[1] || s.Host == args[1] {
				found = true
				continue
			}
			out = append(out, s)
		}
		if !found {
			return fmt.Errorf("server not found: %s", args[1])
		}
		return config.Save(path, out)
	case "pipe":
		if len(args) < 3 || strings.TrimSpace(strings.Join(args[2:], " ")) == "" {
			return errors.New("usage: sshmanager pipe <alias-or-ip> <remote-command>")
		}
		server, err := config.Find(servers, args[1])
		if err != nil {
			return err
		}
		client, err := remote.Dial(remote.Config{Host: config.Endpoint(*server), User: server.User, Password: server.Password, Port: server.Port})
		if err != nil {
			return err
		}
		defer client.Close()
		result, err := client.RunWithInput(context.Background(), strings.Join(args[2:], " "), os.Stdin)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(stdout, result.Stdout); err != nil {
			return err
		}
		if _, err := io.WriteString(stderr, result.Stderr); err != nil {
			return err
		}
		if result.ExitCode != 0 {
			return commandExitError(result.ExitCode)
		}
		return nil
	case "connect":
		if len(args) < 2 {
			return errors.New("connect requires an alias or IP")
		}
		server, err := config.Find(servers, args[1])
		if err != nil {
			return err
		}
		return terminalssh.Connect(*server)
	case "exec":
		script, err := execScript(args[1:], os.Stdin, term.IsTerminal(int(os.Stdin.Fd())))
		if err != nil {
			return err
		}
		server, err := config.Find(servers, args[1])
		if err != nil {
			return err
		}
		client, err := remote.Dial(remote.Config{Host: config.Endpoint(*server), User: server.User, Password: server.Password, Port: server.Port})
		if err != nil {
			return err
		}
		defer client.Close()
		result, err := client.RunScript(context.Background(), script)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(stdout, result.Stdout); err != nil {
			return err
		}
		if _, err := io.WriteString(stderr, result.Stderr); err != nil {
			return err
		}
		if result.ExitCode != 0 {
			return commandExitError(result.ExitCode)
		}
		return nil
	case "sync":
		if len(args) < 5 {
			return errors.New("usage: sshmanager sync <alias-or-ip> <upload|download> <from> <to> [--exclude <pattern> ...]")
		}
		direction := args[2]
		if direction != "upload" && direction != "download" {
			return errors.New("sync direction must be upload or download")
		}
		var excludes []string
		for i := 5; i < len(args); i++ {
			switch args[i] {
			case "--exclude":
				i++
				if i >= len(args) || args[i] == "" {
					return errors.New("sync --exclude requires a pattern")
				}
				excludes = append(excludes, args[i])
			default:
				return fmt.Errorf("unknown sync option %q", args[i])
			}
		}
		server, err := config.Find(servers, args[1])
		if err != nil {
			return err
		}
		client, err := remote.Dial(remote.Config{Host: config.Endpoint(*server), User: server.User, Password: server.Password, Port: server.Port})
		if err != nil {
			return err
		}
		defer client.Close()
		fmt.Fprintf(stderr, "[transfer] %s: %s -> %s\n", direction, args[3], args[4])
		options := remote.TransferOptions{
			Exclude: excludes,
			Progress: func(file string) {
				fmt.Fprintf(stderr, "[transfer] copied: %s\n", file)
			},
			ByteProgress: func(bytes int64) {
				fmt.Fprintf(stderr, "[transfer] archive streamed: %.1f MiB\n", float64(bytes)/(1<<20))
			},
		}
		if direction == "upload" {
			err = client.UploadWithOptions(context.Background(), args[3], args[4], options)
		} else {
			err = client.DownloadWithOptions(context.Background(), args[3], args[4], options)
		}
		if err == nil {
			fmt.Fprintln(stderr, "[transfer] complete")
		}
		return err
	case "recipe":
		if len(args) != 3 {
			return errors.New("usage: sshmanager recipe <alias-or-ip> <recipe.yaml>")
		}
		server, err := config.Find(servers, args[1])
		if err != nil {
			return err
		}
		client, err := remote.Dial(remote.Config{Host: config.Endpoint(*server), User: server.User, Password: server.Password, Port: server.Port})
		if err != nil {
			return err
		}
		defer client.Close()
		data, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		workflow, err := recipe.Parse(data)
		if err != nil {
			return err
		}
		return workflow.Execute(context.Background(), stdout, remoteRunner{client}, client)
	default:
		return fmt.Errorf("unknown command %q (run 'sshmanager help' for usage)", args[0])
	}
}
