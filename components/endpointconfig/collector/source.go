/*
Copyright 2024 The Scitix Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package collector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

type commandFunc func(context.Context, string, ...string) ([]byte, error)
type commandOutputFunc func(context.Context, string, ...string) ([]byte, []byte, error)

type sources struct {
	sysRoot, procRoot string
	netplanDir        string
	netplanRoot       string
	run               commandFunc
	runOutput         commandOutputFunc
}

func hostSources() sources {
	run := runCommand
	runOutput := runCommandOutput
	// In the container deployment PID 1 is the host init. The daemon is also
	// distributed as a host process, where no namespace transition is needed.
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		self, e1 := os.Readlink("/proc/self/ns/mnt")
		initMount, e2 := os.Readlink("/proc/1/ns/mnt")
		if e1 == nil && e2 == nil && self != initMount {
			run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				return runCommand(ctx, "nsenter", append([]string{"--mount=/proc/1/ns/mnt", "--", name}, args...)...)
			}
			runOutput = func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
				return runCommandOutput(ctx, "nsenter", append([]string{"--mount=/proc/1/ns/mnt", "--", name}, args...)...)
			}
		}
	}
	return sources{sysRoot: "/sys", procRoot: "/proc", netplanDir: "/etc/netplan", run: run, runOutput: runOutput}
}

func boundedReason(s string) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, "?"))
	if len(s) <= 256 {
		return s
	}
	s = s[:256]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// Reject truncated output rather than decoding it as a complete observation.
type commandOutput struct {
	buf       bytes.Buffer
	total     *outputLimit
	truncated bool
}

type outputLimit struct {
	mu   sync.Mutex
	used int
}

func (out *commandOutput) Write(p []byte) (int, error) {
	const limit = 2 << 20
	n := len(p)
	used := out.buf.Len()
	if out.total != nil {
		out.total.mu.Lock()
		used = out.total.used
		allowed := limit - used
		if allowed < 0 {
			allowed = 0
		}
		if n > allowed {
			p = p[:allowed]
			out.truncated = true
		}
		out.total.used += len(p)
		out.total.mu.Unlock()
	}
	if out.total == nil && n > limit-used {
		p = p[:max(0, limit-used)]
		out.truncated = true
	}
	_, err := out.buf.Write(p)
	return n, err
}

func runCommand(parent context.Context, name string, args ...string) ([]byte, error) {
	stdout, stderr, err := runCommandOutput(parent, name, args...)
	combined := append(stdout, stderr...)
	if err != nil {
		detail := boundedReason(string(combined))
		if detail != "" {
			return combined, fmt.Errorf("%s: %w: %s", name, err, detail)
		}
	}
	return combined, err
}

func runCommandOutput(parent context.Context, name string, args ...string) ([]byte, []byte, error) {
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PYTHONDONTWRITEBYTECODE=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	var total outputLimit
	var stdout, stderr commandOutput
	stdout.total, stderr.total = &total, &total
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The query exited but a descendant is still holding the output pipe.
		// CommandContext stops watching its context when the leader exits.
		_ = cmd.Cancel()
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if stdout.truncated || stderr.truncated {
		return nil, nil, fmt.Errorf("%s output exceeds 2 MiB", name)
	}
	return stdout.buf.Bytes(), stderr.buf.Bytes(), err
}
