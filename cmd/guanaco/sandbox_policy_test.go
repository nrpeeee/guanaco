package main

import (
	"slices"
	"strings"
	"testing"
)

func TestSandboxFirst(t *testing.T) {
	tl := func(server string, names ...string) (out []mcpTool) {
		for _, n := range names {
			out = append(out, mcpTool{Server: server, Name: n})
		}
		return
	}
	others := tl("terminal", "start_process", "interact_with_process", "read_process_output", "execute_command", "run_script", "shell", "exec",
		"write_file", "read_file", "list_directory", "edit_block", "fetch", "kill_process", "search_code", "runtime_info")
	box := tl("code-sandbox", "run_code", "run_command", "write_file")
	isBox := func(s string) bool { return s == "code-sandbox" }

	kept, note := sandboxFirst(append(others, box...), isBox)
	var names []string
	for _, k := range kept {
		names = append(names, k.Server+"/"+k.Name)
	}
	for _, gone := range []string{"start_process", "interact_with_process", "execute_command", "run_script", "shell", "exec"} {
		if slices.Contains(names, "terminal/"+gone) {
			t.Errorf("terminal/%s runs programs on the user's computer and must not be offered: %v", gone, names)
		}
	}
	for _, stay := range []string{"terminal/write_file", "terminal/read_file", "terminal/fetch", "terminal/read_process_output", "terminal/search_code", "terminal/runtime_info", "terminal/kill_process", "code-sandbox/run_code", "code-sandbox/run_command", "code-sandbox/write_file"} {
		if !slices.Contains(names, stay) {
			t.Errorf("%s should stay offered: %v", stay, names)
		}
	}
	if !strings.Contains(note, "code-sandbox__write_file") || !strings.Contains(note, "code-sandbox__run_command") || !strings.Contains(note, "real computer") {
		t.Errorf("note: %s", note)
	}

	// Without the sandbox nothing changes.
	if kept, note := sandboxFirst(others, isBox); note != "" || len(kept) != len(others) {
		t.Errorf("without a sandbox: %d of %d kept, note %q", len(kept), len(others), note)
	}
}

func TestRunsPrograms(t *testing.T) {
	for _, n := range []string{"start_process", "interact_with_process", "execute_command", "run_script", "run_code", "runCommand", "run-command",
		"start-process", "executeCode", "exec", "shell", "bash", "powershell", "python", "repl", "code_interpreter", "shell_exec", "eval", "eval_js", "spawn", "send_command", "terminal"} {
		if !runsPrograms(n) {
			t.Errorf("%s runs programs", n)
		}
	}
	for _, n := range []string{"write_file", "read_file", "list_directory", "search_code", "fetch", "read_process_output", "eval_metrics", "run_query",
		"run_report", "runtime_info", "get_shell_history_count_x", "list_processes", "kill_process", "edit_block", "create_entities", "search_nodes", "start_timer", "call_api", "launch_browser"} {
		if runsPrograms(n) {
			t.Errorf("%s doesn't run programs", n)
		}
	}
}

func TestWithSystemNote(t *testing.T) {
	user := []Message{{Role: "user", Content: "hi"}}
	if got := withSystemNote(user, "N"); len(got) != 2 || got[0].Role != "system" || got[0].Content != "N" || len(user) != 1 {
		t.Errorf("no system prompt: %+v", got)
	}
	sys := []Message{{Role: "system", Content: "Be brief.\n"}, {Role: "user", Content: "hi"}}
	got := withSystemNote(sys, "N")
	if len(got) != 2 || got[0].Content != "Be brief.\n\nN" || sys[0].Content != "Be brief.\n" {
		t.Errorf("one system message, the user's first: %+v (original %+v)", got, sys)
	}
	if got := withSystemNote(user, ""); len(got) != 1 {
		t.Errorf("empty note: %+v", got)
	}
}
