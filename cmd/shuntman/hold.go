package main

import (
	"encoding/json"
	"fmt"
	"io"
)

// holdLine is the line hold prints once robosled runs it.
type holdLine struct {
	Hold       string `json:"hold"`
	Unbudgeted string `json:"unbudgeted"`
}

// hold is the command a robosled request runs. It reports the admission on one
// stdout line, the grant robosled put in its environment, then waits until the
// pool closes its stdin: the room stays held while the runner runs. Nothing
// else goes to stdout.
func hold(env func(string) string, stdin io.Reader, stdout io.Writer) int {
	b, _ := json.Marshal(holdLine{
		Hold:       env("ROBOSLED_HOLD"),
		Unbudgeted: env("ROBOSLED_UNBUDGETED"),
	})
	if _, err := fmt.Fprintf(stdout, "%s\n", b); err != nil {
		return exitError
	}
	_, _ = io.Copy(io.Discard, stdin)
	return exitOK
}
