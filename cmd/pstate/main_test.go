package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func testRuntime(input string) (runtime, *bytes.Buffer, *bytes.Buffer) {
	out, errOut := new(bytes.Buffer), new(bytes.Buffer)
	return runtime{stdin: strings.NewReader(input), stdout: out, stderr: errOut, getenv: func(string) string { return "" }, userConfigDir: func() (string, error) { return "unused", nil }}, out, errOut
}

func TestCLIEndToEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	cases := []struct {
		args   []string
		input  string
		code   int
		stdout string
	}{
		{[]string{"--file", path, "set", "jobs/2", `{"state":"failed","attempts":3}`}, "", 0, ""},
		{[]string{"--file", path, "set", "jobs/1", "-"}, `{"state":"ready"}`, 0, ""},
		{[]string{"--file", path, "get", "jobs/2"}, "", 0, "{\"attempts\":3,\"state\":\"failed\"}\n"},
		{[]string{"--file", path, "query", `key ^= "jobs/" && .state == "failed"`}, "", 0, "[{\"key\":\"jobs/2\",\"value\":{\"attempts\":3,\"state\":\"failed\"}}]\n"},
		{[]string{"--file", path, "query", "--keys"}, "", 0, "jobs/1\njobs/2\n"},
		{[]string{"--file", path, "apply", "-"}, `[{"op":"delete","key":"jobs/1"},{"op":"set","key":"done","value":true}]`, 0, ""},
		{[]string{"--file", path, "get", "missing"}, "", 3, ""},
	}
	for _, tc := range cases {
		r, out, _ := testRuntime(tc.input)
		code := execute(tc.args, r)
		if code != tc.code || out.String() != tc.stdout {
			t.Errorf("%v code/out=%d/%q want %d/%q", tc.args, code, out.String(), tc.code, tc.stdout)
		}
	}
}

func TestCLIUsageAndHelpStreams(t *testing.T) {
	r, out, errOut := testRuntime("")
	if code := execute([]string{"--help"}, r); code != 0 || !strings.HasPrefix(out.String(), "pstate is") || errOut.Len() != 0 {
		t.Fatalf("help code/out/err=%d/%q/%q", code, out.String(), errOut.String())
	}
	r, out, errOut = testRuntime("")
	r.userConfigDir = func() (string, error) {
		t.Fatal("unknown command touched the state store")
		return "", nil
	}
	if code := execute([]string{"bogus"}, r); code != 2 || out.Len() != 0 || !strings.Contains(errOut.String(), "unknown command") {
		t.Fatalf("usage code/out/err=%d/%q/%q", code, out.String(), errOut.String())
	}
}
