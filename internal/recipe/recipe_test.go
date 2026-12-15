package recipe

import (
	"context"
	"io"
	"reflect"
	"strings"
	"testing"

	"sshmanager/internal/remote"
)

type fakeRunner struct {
	commands []string
	results  []Result
}

func (f *fakeRunner) Run(_ context.Context, command string) (Result, error) {
	f.commands = append(f.commands, command)
	result := f.results[0]
	f.results = f.results[1:]
	return result, nil
}

type syncCall struct {
	direction, from, to string
	options             remote.TransferOptions
}
type fakeSyncer struct{ calls []syncCall }

func (f *fakeSyncer) UploadWithOptions(_ context.Context, from, to string, options remote.TransferOptions) error {
	f.calls = append(f.calls, syncCall{"upload", from, to, options})
	return nil
}
func (f *fakeSyncer) DownloadWithOptions(_ context.Context, from, to string, options remote.TransferOptions) error {
	f.calls = append(f.calls, syncCall{"download", from, to, options})
	return nil
}

func TestExecuteBranchesOnPreviousExitCode(t *testing.T) {
	workflow, err := Parse([]byte(`steps:
  - name: Check prerequisites
    run: "false"
  - name: Deploy
    if:
      exit_code: 1
    then:
      - name: Upload build
        sync:
          direction: upload
          from: ./dist
          to: /opt/app
          exclude: ["*.tmp", "cache"]
      - run: "echo deployed"
    else:
      - run: "echo unexpected"
`))
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{results: []Result{{ExitCode: 1}, {Stdout: "deployed\n", ExitCode: 0}}}
	syncer := &fakeSyncer{}
	var output strings.Builder
	if err := workflow.Execute(context.Background(), &output, runner, syncer); err != nil {
		t.Fatal(err)
	}
	if strings.Join(runner.commands, ",") != "false,echo deployed" {
		t.Fatalf("commands = %v", runner.commands)
	}
	if output.String() != "[recipe] Check prerequisites: starting\n[recipe] Deploy: starting\n[recipe] Upload build: starting\n[transfer] complete\n[recipe] steps[1].if[1]: starting\ndeployed\n" {
		t.Fatalf("output = %q", output.String())
	}
	if len(syncer.calls) != 1 || syncer.calls[0].direction != "upload" || syncer.calls[0].from != "./dist" || syncer.calls[0].to != "/opt/app" || !reflect.DeepEqual(syncer.calls[0].options.Exclude, []string{"*.tmp", "cache"}) || syncer.calls[0].options.Progress == nil || syncer.calls[0].options.ByteProgress == nil {
		t.Fatalf("sync calls = %#v", syncer.calls)
	}
	syncer.calls[0].options.ByteProgress(4 << 20)
	if !strings.HasSuffix(output.String(), "[transfer] archive streamed: 4.0 MiB\n") {
		t.Fatalf("transfer progress output = %q", output.String())
	}
}

func TestExecuteDownloadSyncAndRejectBranchBeforeCommand(t *testing.T) {
	workflow, err := Parse([]byte(`steps:
  - sync:
      direction: download
      from: /var/log/app.log
      to: ./logs/app.log
`))
	if err != nil {
		t.Fatal(err)
	}
	syncer := &fakeSyncer{}
	if err := workflow.Execute(context.Background(), io.Discard, nil, syncer); err != nil {
		t.Fatal(err)
	}
	if len(syncer.calls) != 1 || syncer.calls[0].direction != "download" || syncer.calls[0].from != "/var/log/app.log" || syncer.calls[0].to != "./logs/app.log" || syncer.calls[0].options.Progress == nil {
		t.Fatalf("sync calls = %#v", syncer.calls)
	}
	needsResult, err := Parse([]byte("steps:\n  - if:\n      exit_code: 0\n    then:\n      - run: echo never\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := needsResult.Execute(context.Background(), io.Discard, &fakeRunner{}, nil); err == nil {
		t.Fatal("expected a branch without a previous command to fail")
	}
}
