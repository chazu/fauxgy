package agent

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// RunProgram starts argv[0] directly, with no shell and no standard input.
// It returns stdout and stderr together, cut to maxOutput bytes. The program
// stays in this process's group, so a signal to the group stops it too.
func RunProgram(ctx context.Context, argv []string, maxOutput int) (string, int, error) {
	if len(argv) == 0 {
		return "", -1, errors.New("no program to run")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out := newCapture(maxOutput)
	cmd.Stdout = out
	cmd.Stderr = out
	// A child of the program can keep the output pipe open. Do not wait for
	// it longer than this after the program is stopped.
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	text := out.String()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return text, 0, nil
	case ctx.Err() != nil:
		return text, -1, ctx.Err()
	case errors.As(err, &exitErr):
		return text, exitErr.ExitCode(), nil
	default:
		return text, -1, fmt.Errorf("could not run %q: %w", argv[0], err)
	}
}

// capture keeps the start and the end of what is written to it, and counts
// the bytes that it drops between them.
type capture struct {
	mu      sync.Mutex
	headMax int
	tailMax int
	head    []byte
	tail    []byte
	dropped int
}

func newCapture(limit int) *capture {
	if limit < 2 {
		limit = 2
	}
	headMax := limit * 6 / 10
	return &capture{headMax: headMax, tailMax: limit - headMax}
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if room := c.headMax - len(c.head); room > 0 {
		take := min(room, len(p))
		c.head = append(c.head, p[:take]...)
		p = p[take:]
	}
	if len(p) > 0 {
		c.tail = append(c.tail, p...)
		if over := len(c.tail) - c.tailMax; over > 0 {
			c.dropped += over
			c.tail = append(c.tail[:0], c.tail[over:]...)
		}
	}
	return n, nil
}

func (c *capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	b.Write(c.head)
	if c.dropped > 0 {
		fmt.Fprintf(&b, "\n[... %d bytes of output left out ...]\n", c.dropped)
	}
	b.Write(c.tail)
	// A cut can split a character.
	return strings.ToValidUTF8(b.String(), "?")
}
