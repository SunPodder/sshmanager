---
name: sshmanager-remote
description: Use sshmanager to execute inline or stdin-fed Bash scripts, debug saved SSH hosts, and run YAML command/file-transfer recipes.
---

# sshmanager remote operations

Use this skill when a task requires inspecting, debugging, or operating a host stored in sshmanager. The CLI reads credentials from `~/.config/sshmanager/servers.json`; do not read or print that file because it contains plaintext passwords.

## Select a host

```sh
sshmanager list
```

Use the host's alias or IP in the commands below. SSH host keys are verified against `~/.ssh/known_hosts` (or `SSH_KNOWN_HOSTS` if set); do not disable host-key checking to bypass a failure.

## Run Bash scripts

Run inline, multi-command Bash:

```sh
sshmanager exec <alias-or-ip> -- 'cd /srv/myapp && git status --short; uname -a'
```

Or feed a regular script on stdin:

```sh
sshmanager exec <alias-or-ip> < ./diagnose.sh
# or
cat ./diagnose.sh | sshmanager exec <alias-or-ip>
```

`exec` starts non-interactive Bash on the remote host, sends it the script, prints stdout and stderr, and returns the remote Bash exit status. It uses the saved SSH credentials and does not allocate a terminal. Inline content after `--` can include several commands and shell operators (`;`, `&&`, `||`, pipes, redirections); quote it as one argument to prevent local-shell expansion. Use stdin for multiline scripts. Commands must not require interactive input.

Prefer read-only inspection before changing remote state. Treat each command as trusted shell code running with the saved account's permissions. Do not run destructive or irreversible commands unless the task explicitly authorizes them. Never place credentials or secrets directly in command text or output.

## Write and run recipes

Recipes are YAML files with ordered `steps`. Each step must contain exactly one `run`, `if`, or `sync` action. A step may also include an optional `name` to label it; recipe progress logs use that name instead of the step index when present. `run` is a plain remote shell command. A branch checks the exit code of the most recent `run`; `sync` does not replace that result. Nested branches use the same structure.

```yaml
steps:
  - name: Build
    run: "make build"
  - name: Deploy after a successful build
    if:
      exit_code: 0
    then:
      - name: Upload artifacts
        sync:
          direction: upload
          from: ./dist/
          to: /opt/myapp/
          when_changed: true
      - run: "sudo systemctl restart myapp"
    else:
      - run: "echo build failed"
```

Run it with:

```sh
sshmanager recipe <alias-or-ip> ./deploy.yaml
```

Commands run sequentially on the remote host. A non-zero command exit code is available to a following `if` step; it does not itself abort the recipe. SSH transport failures and sync failures stop execution. `exit_code` matches exactly. The `then` branch runs on a match; otherwise `else` runs if present.

### File sync

A sync direction is `upload` (local `from` to remote `to`) or `download` (remote `from` to local `to`). Paths are interpreted from the CLI's local working directory and remote login shell/filesystem context. Directory sync is recursive.

`when_changed: true` skips files whose size and modification time match. A changed file is copied in full; there is no resume or partial-file mode. Use `exclude` with a list of repeatable `filepath.Match` patterns to omit paths relative to the sync root; patterns use `/` separators, and matching directories are pruned. For example, `exclude: ["*.tmp", "cache"]` skips root-level `.tmp` files and the `cache` directory (including its contents). Transfers use SFTP over the SSH connection (the remote SSH server must have the SFTP subsystem enabled; no `scp` binary or separate daemon is required).

The CLI accepts the equivalent repeatable `--exclude <pattern>` option, alongside `--all`:

```sh
sshmanager sync <alias-or-ip> upload ./dist /opt/myapp --exclude '*.tmp' --exclude cache
```

Example: download remote logs after a successful check:

```yaml
steps:
  - run: "test -r /var/log/myapp/app.log"
  - if:
      exit_code: 0
    then:
      - sync:
          direction: download
          from: /var/log/myapp/app.log
          to: ./logs/app.log
          when_changed: true
```

Recipes execute arbitrary trusted commands on the host. Review commands and both sides of any sync before running; be especially careful with shell expansions, remote paths, overwrites, service restarts, and deletion commands.
