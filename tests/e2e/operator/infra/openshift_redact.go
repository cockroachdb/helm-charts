package infra

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"time"
)

// kubeadminPassword matches the passwords openshift-install generates, four groups of
// five characters.
var kubeadminPassword = regexp.MustCompile(`\b[[:alnum:]]{5}(-[[:alnum:]]{5}){3}\b`)

// outputWait limits how long runRedacted waits for output after the command exits.
var outputWait = 10 * time.Second

// runRedacted runs the command and writes its output line by line, without the
// kubeadmin password. openshift-install prints it, and CI job logs are public.
func runRedacted(cmd *exec.Cmd, output io.Writer) error {
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	cmd.WaitDelay = outputWait

	done := make(chan struct{})
	go func() {
		defer close(done)
		lines := bufio.NewReader(reader)
		for {
			line, err := lines.ReadString('\n')
			fmt.Fprint(output, kubeadminPassword.ReplaceAllString(line, "<redacted>"))
			if err != nil {
				return
			}
		}
	}()

	err := cmd.Run()
	_ = writer.Close()
	<-done
	// The command itself succeeded, only a process it left behind still held the output.
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}
