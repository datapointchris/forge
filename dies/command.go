package dies

import (
	"context"
	"io"
	"os/exec"
)

// runProcess is the one place the dies start a process. runIn, pipeTo and
// runValidator each shape its output for their callers, and every git, gh,
// uv and validator call in this package goes through one of them. runValidator
// hands back a validator's whole complaint, and each validator's caller picks
// the line a person reads.
//
// A nil stdin reads from the null device, and a nil stdout or stderr discards
// that stream. Passing one writer as both stdout and stderr interleaves the two
// in the order the process wrote them, as exec.Cmd.CombinedOutput does.
func runProcess(ctx context.Context, dir string, stdin io.Reader, stdout, stderr io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}
