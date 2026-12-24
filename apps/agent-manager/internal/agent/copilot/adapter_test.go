package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/agent"
	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/process"
	"github.com/coco-papiyon/maatgen/apps/agent-manager/internal/protocol"
)

func TestCheckAndRunCopilot(t *testing.T) {
	t.Setenv("MAATGEN_COPILOT_HELPER", "1")
	adapter := New(os.Args[0])
	adapter.prefixArgs = []string{"-test.run=TestCopilotHelper", "--"}
	info, err := adapter.Check(context.Background())
	if err != nil {
		t.Fatalf("check Copilot: %v", err)
	}
	if info.Name != protocol.AgentCopilot || info.Version != "GitHub Copilot CLI 1.0.51" || !filepath.IsAbs(info.Path) {
		t.Fatalf("info = %#v", info)
	}

	repository := t.TempDir()
	var outputs []agent.Output
	result, err := adapter.Run(context.Background(), agent.RunRequest{
		Directory: repository, Prompt: "implement the task", ThreadID: "session-123", Model: "gpt-5.4", Timeout: time.Second,
	}, func(output agent.Output) error { outputs = append(outputs, output); return nil })
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("run = %#v, err = %v", result, err)
	}
	arguments := emittedArguments(t, outputs)
	joined := strings.Join(arguments, " ")
	for _, expected := range []string{"-C " + repository, "--prompt implement the task", "--output-format json", "--allow-all", "--no-ask-user", "--resume=session-123", "--model gpt-5.4"} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("arguments %q do not contain %q", joined, expected)
		}
	}
	if !hasOutput(outputs, agent.OutputStderr, "diagnostic") {
		t.Fatalf("outputs = %#v", outputs)
	}
}

func TestCopilotFinishesWhenCLIDoesNotExit(t *testing.T) {
	t.Setenv("MAATGEN_COPILOT_HELPER", "1")
	adapter := New(os.Args[0])
	adapter.prefixArgs = []string{"-test.run=TestCopilotHelper", "--"}

	for _, test := range []struct {
		prompt   string
		exitCode int
	}{
		{prompt: "complete and hang"},
		{prompt: "fail and hang", exitCode: 7},
	} {
		t.Run(test.prompt, func(t *testing.T) {
			var finalUsage *float64
			result, err := adapter.Run(context.Background(), agent.RunRequest{
				Directory: t.TempDir(), Prompt: test.prompt, Timeout: 10 * time.Second,
			}, func(output agent.Output) error {
				parsed := ParseLine(output.Line)
				if parsed.Usage != nil {
					finalUsage = parsed.Usage.AICredits
				}
				return nil
			})
			if err != nil || result.Canceled || result.TimedOut || result.ExitCode != test.exitCode {
				t.Fatalf("run = %#v, err = %v", result, err)
			}
			if finalUsage == nil || *finalUsage != 0.33 {
				t.Fatalf("missing final Copilot usage: %v", finalUsage)
			}
		})
	}
}

func TestCopilotCanBeCancelledWhileWaitingForCLIExit(t *testing.T) {
	t.Setenv("MAATGEN_COPILOT_HELPER", "1")
	adapter := New(os.Args[0])
	adapter.prefixArgs = []string{"-test.run=TestCopilotHelper", "--"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var cancelTimer *time.Timer
	result, err := adapter.Run(ctx, agent.RunRequest{
		Directory: t.TempDir(), Prompt: "cancel after idle", Timeout: 8 * time.Second,
	}, func(output agent.Output) error {
		if strings.Contains(output.Line, "session.idle") {
			cancelTimer = time.AfterFunc(200*time.Millisecond, cancel)
		}
		return nil
	})
	if cancelTimer != nil {
		cancelTimer.Stop()
	}
	if !result.Canceled || result.TimedOut || !errors.Is(err, process.ErrCanceled) {
		t.Fatalf("cancel result = %#v, err = %v", result, err)
	}
}

func TestCopilotHelper(t *testing.T) {
	if os.Getenv("MAATGEN_COPILOT_HELPER") != "1" {
		return
	}
	arguments := afterSeparator(os.Args)
	if len(arguments) == 1 && arguments[0] == "--version" {
		fmt.Println("GitHub Copilot CLI 1.0.51")
		os.Exit(0)
	}
	for index, argument := range arguments {
		if argument != "--prompt" || index+1 == len(arguments) {
			continue
		}
		switch arguments[index+1] {
		case "complete and hang":
			fmt.Println(`{"type":"assistant.turn_end","data":{"turnId":"1"}}`)
			fmt.Println(`{"type":"session.task_complete","data":{}}`)
			fmt.Println(`{"type":"session.idle","agentId":"subagent","data":{}}`)
			time.Sleep(exitGrace + 300*time.Millisecond)
			fmt.Println(`{"type":"session.idle","data":{}}`)
			fmt.Println(`{"type":"assistant.usage","data":{"copilotUsage":{"totalNanoAiu":330000000}}}`)
			time.Sleep(15 * time.Second)
		case "fail and hang":
			fmt.Println(`{"type":"result","exitCode":7,"usage":{"premiumRequests":0.33}}`)
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
			time.Sleep(15 * time.Second)
		case "cancel after idle":
			fmt.Println(`{"type":"session.idle","data":{}}`)
			_ = os.Stdout.Close()
			_ = os.Stderr.Close()
			time.Sleep(15 * time.Second)
		}
		break
	}
	encoded, _ := json.Marshal(arguments)
	fmt.Printf("args=%s\n", encoded)
	fmt.Fprintln(os.Stderr, "diagnostic")
	os.Exit(0)
}

func emittedArguments(t *testing.T, outputs []agent.Output) []string {
	t.Helper()
	for _, output := range outputs {
		if output.Stream == agent.OutputStdout && strings.HasPrefix(output.Line, "args=") {
			var arguments []string
			if err := json.Unmarshal([]byte(strings.TrimPrefix(output.Line, "args=")), &arguments); err != nil {
				t.Fatal(err)
			}
			return arguments
		}
	}
	t.Fatalf("arguments not emitted: %#v", outputs)
	return nil
}

func hasOutput(outputs []agent.Output, stream agent.OutputStream, value string) bool {
	for _, output := range outputs {
		if output.Stream == stream && strings.Contains(output.Line, value) {
			return true
		}
	}
	return false
}

func afterSeparator(arguments []string) []string {
	for index, argument := range arguments {
		if argument == "--" {
			return arguments[index+1:]
		}
	}
	return nil
}
