package main

import (
	"errors"
	"fmt"
	"os"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "sshmanager:", err)
		code := 1
		var commandErr interface{ ExitCode() int }
		if errors.As(err, &commandErr) {
			code = commandErr.ExitCode()
		}
		os.Exit(code)
	}
}
