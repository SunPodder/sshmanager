// Package recipe parses and executes ordered YAML command and sync recipes.
package recipe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"

	"sshmanager/internal/remote"
)

// Result is the result of one remote command.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner executes a shell command on a remote host.
type Runner interface {
	Run(context.Context, string) (Result, error)
}

// Syncer copies a path between the local and remote hosts.
type Syncer interface {
	UploadWithOptions(context.Context, string, string, remote.TransferOptions) error
	DownloadWithOptions(context.Context, string, string, remote.TransferOptions) error
}

// Recipe is an ordered collection of steps.
type Recipe struct {
	Steps []Step `yaml:"steps"`
}

// Step contains exactly one action: run, if, or sync.
type Step struct {
	Name string     `yaml:"name,omitempty"`
	Run  *string    `yaml:"run,omitempty"`
	If   *Condition `yaml:"if,omitempty"`
	Then []Step     `yaml:"then,omitempty"`
	Else []Step     `yaml:"else,omitempty"`
	Sync *Sync      `yaml:"sync,omitempty"`
}

// Condition selects a branch based on the most recent command's exit code.
type Condition struct {
	ExitCode *int `yaml:"exit_code"`
}

// Sync describes a directional local/remote file copy.
type Sync struct {
	Direction string   `yaml:"direction"`
	From      string   `yaml:"from"`
	To        string   `yaml:"to"`
	Exclude   []string `yaml:"exclude,omitempty"`
}

// Parse decodes a YAML recipe and rejects empty or malformed recipes.
func Parse(data []byte) (Recipe, error) {
	var recipe Recipe
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&recipe); err != nil {
		return Recipe{}, fmt.Errorf("parse recipe: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Recipe{}, errors.New("parse recipe: multiple YAML documents are not supported")
		}
		return Recipe{}, fmt.Errorf("parse recipe: %w", err)
	}
	if err := recipe.Validate(); err != nil {
		return Recipe{}, err
	}
	return recipe, nil
}

// Validate checks that a recipe contains at least one well-formed action.
func (r Recipe) Validate() error {
	if len(r.Steps) == 0 {
		return errors.New("recipe must contain at least one step")
	}
	return validateSteps(r.Steps, "steps")
}

func validateSteps(steps []Step, path string) error {
	for i, step := range steps {
		stepPath := fmt.Sprintf("%s[%d]", path, i)
		if strings.TrimSpace(step.Name) != step.Name {
			return fmt.Errorf("%s: name must not have leading or trailing whitespace", stepPath)
		}
		actions := 0
		if step.Run != nil {
			actions++
			if strings.TrimSpace(*step.Run) == "" {
				return fmt.Errorf("%s: run command must not be empty", stepPath)
			}
		}
		if step.If == nil && (len(step.Then) > 0 || len(step.Else) > 0) {
			return fmt.Errorf("%s: then/else require an if condition", stepPath)
		}
		if step.If != nil {
			actions++
			if step.If.ExitCode == nil {
				return fmt.Errorf("%s: if requires exit_code", stepPath)
			}
			if err := validateSteps(step.Then, stepPath+".then"); err != nil {
				return err
			}
			if len(step.Else) > 0 {
				if err := validateSteps(step.Else, stepPath+".else"); err != nil {
					return err
				}
			}
		}
		if step.Sync != nil {
			actions++
			if step.Sync.From == "" || step.Sync.To == "" {
				return fmt.Errorf("%s: sync requires non-empty from and to", stepPath)
			}
			switch step.Sync.Direction {
			case "upload", "download":
			default:
				return fmt.Errorf("%s: sync direction must be upload or download", stepPath)
			}
		}
		if actions != 1 {
			return fmt.Errorf("%s: step must contain exactly one action (run, if, or sync)", stepPath)
		}
	}
	return nil
}

// Execute runs each step in order. Command stdout and stderr are written to output;
// conditional steps inspect the most recent command's exit code. Sync steps do not
// change that command result. A missing runner or syncer is only an error if needed.
func (r Recipe) Execute(ctx context.Context, output io.Writer, runner Runner, syncer Syncer) error {
	if err := r.Validate(); err != nil {
		return err
	}
	var last *Result
	return executeSteps(ctx, output, runner, syncer, r.Steps, &last, "steps")
}

func executeSteps(ctx context.Context, output io.Writer, runner Runner, syncer Syncer, steps []Step, last **Result, path string) error {
	for i, step := range steps {
		stepPath := fmt.Sprintf("%s[%d]", path, i)
		stepLabel := stepPath
		if step.Name != "" {
			stepLabel = step.Name
		}
		if output != nil {
			if _, err := fmt.Fprintf(output, "[recipe] %s: starting\n", stepLabel); err != nil {
				return fmt.Errorf("%s: write progress: %w", stepPath, err)
			}
		}
		switch {
		case step.Run != nil:
			if runner == nil {
				return fmt.Errorf("%s: no command runner configured", stepPath)
			}
			result, err := runner.Run(ctx, *step.Run)
			if err != nil {
				return fmt.Errorf("%s: run command: %w", stepPath, err)
			}
			if output != nil {
				if _, err := io.WriteString(output, result.Stdout); err != nil {
					return fmt.Errorf("%s: write command stdout: %w", stepPath, err)
				}
				if _, err := io.WriteString(output, result.Stderr); err != nil {
					return fmt.Errorf("%s: write command stderr: %w", stepPath, err)
				}
			}
			*last = &result
		case step.If != nil:
			if *last == nil {
				return fmt.Errorf("%s: if requires a preceding command", stepPath)
			}
			branch := step.Else
			if (*last).ExitCode == *step.If.ExitCode {
				branch = step.Then
			}
			if err := executeSteps(ctx, output, runner, syncer, branch, last, stepPath+".if"); err != nil {
				return err
			}
		case step.Sync != nil:
			if syncer == nil {
				return fmt.Errorf("%s: no file syncer configured", stepPath)
			}
			options := remote.TransferOptions{
				Exclude: step.Sync.Exclude,
				Progress: func(file string) {
					if output != nil {
						_, _ = fmt.Fprintf(output, "[transfer] copied: %s\n", file)
					}
				},
				ByteProgress: func(bytes int64) {
					if output != nil {
						_, _ = fmt.Fprintf(output, "[transfer] archive streamed: %.1f MiB\n", float64(bytes)/(1<<20))
					}
				},
			}
			var err error
			if step.Sync.Direction == "upload" {
				err = syncer.UploadWithOptions(ctx, step.Sync.From, step.Sync.To, options)
			} else {
				err = syncer.DownloadWithOptions(ctx, step.Sync.From, step.Sync.To, options)
			}
			if err != nil {
				return fmt.Errorf("%s: sync: %w", stepPath, err)
			}
			if output != nil {
				if _, err := fmt.Fprintln(output, "[transfer] complete"); err != nil {
					return fmt.Errorf("%s: write transfer completion: %w", stepPath, err)
				}
			}
		}
	}
	return nil
}
