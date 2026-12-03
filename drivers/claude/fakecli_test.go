//go:build unix

package claude

// The test binary doubles as a fake Claude CLI: when AGENTD_FAKE_CLAUDE is
// set, TestMain replays a recorded transcript instead of running tests.
//
//	AGENTD_FAKE_TRANSCRIPT  jsonl file to replay
//	AGENTD_FAKE_MODE        "" | noresult | stall | linger | spawn
//	AGENTD_FAKE_EXIT        exit code (default 0)
//	AGENTD_FAKE_ARGS_LOG    file receiving argv, one per line
//	AGENTD_FAKE_STDIN_LOG   file receiving every stdin line
//	AGENTD_FAKE_PID         (spawn) file receiving the grandchild pid
//	AGENTD_FAKE_ENV_LOG     file receiving the environment, one per line

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("AGENTD_FAKE_CLAUDE") != "" {
		os.Exit(runFake())
	}
	os.Exit(m.Run())
}

func runFake() int {
	mode := os.Getenv("AGENTD_FAKE_MODE")
	exitCode, _ := strconv.Atoi(os.Getenv("AGENTD_FAKE_EXIT"))
	if p := os.Getenv("AGENTD_FAKE_ARGS_LOG"); p != "" {
		_ = os.WriteFile(p, []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	}
	if p := os.Getenv("AGENTD_FAKE_ENV_LOG"); p != "" {
		_ = os.WriteFile(p, []byte(strings.Join(os.Environ(), "\n")), 0o600)
	}
	var stdinLog *os.File
	if p := os.Getenv("AGENTD_FAKE_STDIN_LOG"); p != "" {
		stdinLog, _ = os.Create(p)
		defer stdinLog.Close()
	}

	// stdin reader: lines go to a channel, closed at EOF
	in := make(chan map[string]any, 16)
	go func() {
		defer close(in)
		r := bufio.NewReader(os.Stdin)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				if stdinLog != nil {
					stdinLog.Write(line)
				}
				var m map[string]any
				if json.Unmarshal(line, &m) == nil {
					in <- m
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// like the real CLI: first frame must be the user message
	select {
	case m := <-in:
		if m["type"] != "user" {
			fmt.Fprintln(os.Stderr, "fake: first frame is not a user message")
			return 98
		}
	case <-time.After(10 * time.Second):
		fmt.Fprintln(os.Stderr, "fake: no prompt")
		return 97
	}

	if mode == "spawn" {
		cmd := exec.Command("/bin/sh", "-c", "trap '' TERM; sleep 300")
		if err := cmd.Start(); err != nil {
			return 96
		}
		_ = os.WriteFile(os.Getenv("AGENTD_FAKE_PID"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
		select {}
	}

	data, err := os.ReadFile(os.Getenv("AGENTD_FAKE_TRANSCRIPT"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake:", err)
		return 95
	}
	out := bufio.NewWriter(os.Stdout)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]any
		_ = json.Unmarshal([]byte(line), &m)
		if m["type"] == "result" && (mode == "noresult" || mode == "stall") {
			break
		}
		out.WriteString(line + "\n")
		out.Flush()
		if m["type"] == "control_request" {
			if !awaitControlResponse(in, m["request_id"].(string)) {
				fmt.Fprintln(os.Stderr, "fake: no control_response")
				return 94
			}
		}
	}
	switch mode {
	case "stall", "linger":
		select {}
	case "noresult":
		return exitCode
	}
	// after the result the real CLI waits for stdin EOF, then exits
	for {
		select {
		case _, ok := <-in:
			if !ok {
				return exitCode
			}
		case <-time.After(10 * time.Second):
			fmt.Fprintln(os.Stderr, "fake: stdin never closed")
			return 93
		}
	}
}

func awaitControlResponse(in <-chan map[string]any, requestID string) bool {
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-in:
			if !ok {
				return false
			}
			if m["type"] != "control_response" {
				continue
			}
			resp, _ := m["response"].(map[string]any)
			if resp["request_id"] == requestID {
				return true
			}
		case <-timeout:
			return false
		}
	}
}
