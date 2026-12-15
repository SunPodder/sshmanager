package main

import (
	"strings"
	"testing"
)

func TestHelpCommand(t *testing.T) {
	var stdout, stderr strings.Builder
	if err := run([]string{"help"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Usage: sshmanager", "sync <alias-or-ip>", "help [command]", "tar over SSH"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("help output missing %q: %s", want, stdout.String())
		}
	}
	if strings.Contains(stdout.String(), "--all") || strings.Contains(stdout.String(), "matching regular files") {
		t.Fatalf("help output still documents change-only sync: %s", stdout.String())
	}
}

func TestDumpCommandRequiresNoMoreThanOneSelector(t *testing.T) {
	var stdout, stderr strings.Builder
	if err := run([]string{"dump", "one", "two"}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "usage: sshmanager dump") {
		t.Fatalf("dump error = %v, want usage error", err)
	}
}

func TestExecScriptAcceptsInlineCompoundCommands(t *testing.T) {
	want := "cd /srv/app && echo ready; uname -a"
	got, err := execScript([]string{"host", "--", "cd /srv/app && echo ready; uname -a"}, strings.NewReader(""), true)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("script = %q, want %q", got, want)
	}
}

func TestExecScriptReadsMultilineStdin(t *testing.T) {
	want := "set -e\nprintf 'hello\\n'\nid"
	got, err := execScript([]string{"host"}, strings.NewReader(want), false)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("script = %q, want %q", got, want)
	}
}

func TestExecScriptRejectsMissingOrInteractiveScript(t *testing.T) {
	if _, err := execScript([]string{"host"}, strings.NewReader(""), true); err == nil {
		t.Fatal("expected interactive empty input to fail")
	}
	if _, err := execScript([]string{"host", "echo", "oops"}, strings.NewReader(""), true); err == nil {
		t.Fatal("expected missing -- separator to fail")
	}
}
