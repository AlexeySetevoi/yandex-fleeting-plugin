package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const roleEnv = "TEST_PROCESS_ROLE"

// TestMain: тестовый бинарник запускает сам себя в роли раннера, а тот — в роли
// плагина.
func TestMain(m *testing.M) {
	switch os.Getenv(roleEnv) {
	case "runner":
		_ = command("plugin", os.Stdout).Run()
	case "plugin":
		fmt.Println(os.Getpid())
		main()
	default:
		os.Exit(m.Run())
	}
}

func command(role string, stdout *os.File) *exec.Cmd {
	cmd := exec.Command(os.Args[0]) //nolint:gosec // запускаем сами себя
	cmd.Env = append(os.Environ(), roleEnv+"="+role,
		// без этой пары go-plugin не начинает обслуживание
		"FLEETING_INSTANCE_GROUP_PLUGIN=4c6410b1-cb78-4962-8c76-ab936d0ea908")
	cmd.Stdout = stdout
	return cmd
}

func TestPluginExitsWhenRunnerIsKilled(t *testing.T) {
	// Оба процесса держат пишущий конец: EOF придёт, когда умрёт и плагин.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() = %v", err)
	}
	defer func() { _ = r.Close() }()

	runner := command("runner", w)
	if err := runner.Start(); err != nil {
		t.Fatalf("could not start the runner: %v", err)
	}
	defer func() { _ = runner.Process.Kill() }()
	_ = w.Close()

	_ = r.SetReadDeadline(time.Now().Add(30 * time.Second))
	output := bufio.NewReader(r)

	line, err := output.ReadString('\n')
	if err != nil {
		t.Fatalf("could not read the plugin pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("plugin pid: %v", err)
	}
	if _, err := output.ReadString('\n'); err != nil {
		t.Fatalf("the plugin did not start serving: %v", err)
	}

	// раннер жив: плагин переживает и сигнал, и проверки родителя
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("could not signal the plugin: %v", err)
	}
	_ = r.SetReadDeadline(time.Now().Add(2 * parentCheckInterval))
	if _, err := io.Copy(io.Discard, output); !os.IsTimeout(err) {
		t.Fatalf("the plugin exited while the runner was alive: %v", err)
	}

	if err := runner.Process.Kill(); err != nil {
		t.Fatalf("could not kill the runner: %v", err)
	}
	_ = runner.Wait()

	_ = r.SetReadDeadline(time.Now().Add(15 * time.Second))
	if _, err := io.Copy(io.Discard, output); err != nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the plugin outlived the killed runner: %v", err)
	}
}
