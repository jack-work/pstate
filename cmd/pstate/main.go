package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jack-work/pstate"
)

const helpText = `pstate is a schema-free persistent JSON state store for jobs.

Usage:
  pstate [--file PATH] get KEY
  pstate [--file PATH] set KEY JSON
  pstate [--file PATH] delete KEY [KEY ...]
  pstate [--file PATH] query [--jsonl|--keys] [EXPRESSION]
  pstate [--file PATH] apply [JSON|-]
  pstate [--file PATH] stats

Global options:
  --file PATH   Store file (default: $PSTATE_FILE or user config/pstate/state.json)
  -h, --help    Show this guide

Query examples:
  key ^= "jobs/" && .state == "failed"
  .attempts >= 3 && (.owner == "orchard" || !.owner)
  value["odd key"] *= "needle"

Query selectors:
  key, value, .field, value.field, .runs[0], value["odd key"]

Query operators:
  ==  !=  <  <=  >  >=  ^= (prefix)  $= (suffix)  *= (substring)
  !   &&  ||  ( )

Values and query literals are JSON. Missing paths do not match comparisons; a
bare selector tests existence, so !.owner means that owner is absent. Query
results are always sorted by key. Mutations are atomic across processes.

apply input is an ordered JSON array:
  [{"op":"set","key":"job/1","value":{"state":"ready"}},
   {"op":"delete","key":"job/old"}]

Exit status: 0 success, 1 operational error, 2 usage error, 3 key not found.
`

type runtime struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	getenv         func(string) string
	userConfigDir  func() (string, error)
}
type notFoundError struct{ key string }

func (e notFoundError) Error() string { return fmt.Sprintf("key %q not found", e.key) }

type usageError struct{ message string }

func (e usageError) Error() string { return e.message }

type applyEdit struct {
	Op    string          `json:"op"`
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

func main() {
	r := runtime{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv, userConfigDir: os.UserConfigDir}
	os.Exit(execute(os.Args[1:], r))
}

func execute(args []string, r runtime) int {
	err := run(args, r)
	if err == nil {
		return 0
	}
	var usage usageError
	if errors.As(err, &usage) {
		fmt.Fprintf(r.stderr, "pstate: %s\nTry 'pstate --help' for usage.\n", usage.message)
		return 2
	}
	var missing notFoundError
	if errors.As(err, &missing) {
		fmt.Fprintf(r.stderr, "pstate: %v\n", err)
		return 3
	}
	fmt.Fprintf(r.stderr, "pstate: %v\n", err)
	return 1
}

func run(args []string, r runtime) error {
	fs := flag.NewFlagSet("pstate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var file string
	var help bool
	fs.StringVar(&file, "file", "", "store file")
	fs.BoolVar(&help, "help", false, "show help")
	fs.BoolVar(&help, "h", false, "show help")
	if err := fs.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if help {
		_, err := fmt.Fprint(r.stdout, helpText)
		return err
	}
	remaining := fs.Args()
	if len(remaining) == 0 {
		return usageError{"command is required"}
	}
	command, commandArgs := remaining[0], remaining[1:]
	if command == "help" {
		_, err := fmt.Fprint(r.stdout, helpText)
		return err
	}
	switch command {
	case "get", "set", "delete", "query", "apply", "stats":
	default:
		return usageError{fmt.Sprintf("unknown command %q", command)}
	}
	if file == "" {
		file = r.getenv("PSTATE_FILE")
	}
	if file == "" {
		dir, err := r.userConfigDir()
		if err != nil {
			return fmt.Errorf("find user config directory: %w", err)
		}
		file = filepath.Join(dir, "pstate", "state.json")
	}
	store, err := pstate.Open(file)
	if err != nil {
		return err
	}
	switch command {
	case "get":
		return get(store, commandArgs, r)
	case "set":
		return set(store, commandArgs, r)
	case "delete":
		return deleteKeys(store, commandArgs)
	case "query":
		return query(store, commandArgs, r)
	case "apply":
		return apply(store, commandArgs, r)
	case "stats":
		return stats(store, commandArgs, r)
	default:
		panic("unreachable validated command")
	}
}

func get(store *pstate.Store, args []string, r runtime) error {
	if len(args) != 1 {
		return usageError{"get requires exactly one KEY"}
	}
	value, ok, err := store.Get(args[0])
	if err != nil {
		return err
	}
	if !ok {
		return notFoundError{args[0]}
	}
	_, err = fmt.Fprintln(r.stdout, value.String())
	return err
}

func set(store *pstate.Store, args []string, r runtime) error {
	if len(args) != 2 {
		return usageError{"set requires KEY and JSON"}
	}
	data, err := input(args[1], r.stdin)
	if err != nil {
		return err
	}
	value, err := pstate.ParseValue(data)
	if err != nil {
		return err
	}
	_, err = store.Set(args[0], value)
	return err
}

func deleteKeys(store *pstate.Store, args []string) error {
	if len(args) == 0 {
		return usageError{"delete requires at least one KEY"}
	}
	var patch pstate.Patch
	for _, key := range args {
		patch = patch.Delete(key)
	}
	_, err := store.Apply(patch)
	return err
}

func query(store *pstate.Store, args []string, r runtime) error {
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var jsonl, keys bool
	fs.BoolVar(&jsonl, "jsonl", false, "emit one entry per line")
	fs.BoolVar(&keys, "keys", false, "emit keys only")
	if err := fs.Parse(args); err != nil {
		return usageError{err.Error()}
	}
	if jsonl && keys {
		return usageError{"query accepts only one of --jsonl and --keys"}
	}
	if fs.NArg() > 1 {
		return usageError{"query expression must be one quoted argument"}
	}
	expression := ""
	if fs.NArg() == 1 {
		expression = fs.Arg(0)
	}
	compiled, err := pstate.ParseQuery(expression)
	if err != nil {
		return err
	}
	snapshot, err := store.Read()
	if err != nil {
		return err
	}
	entries := make([]pstate.Entry, 0)
	snapshot.Range(func(key string, value pstate.Value) bool {
		match, matchErr := compiled.Match(key, value)
		if matchErr != nil {
			err = matchErr
			return false
		}
		if match {
			entries = append(entries, pstate.Entry{Key: key, Value: value})
		}
		return true
	})
	if err != nil {
		return err
	}
	if keys {
		for _, entry := range entries {
			if _, err := fmt.Fprintln(r.stdout, entry.Key); err != nil {
				return err
			}
		}
		return nil
	}
	encoder := json.NewEncoder(r.stdout)
	encoder.SetEscapeHTML(false)
	if jsonl {
		for _, entry := range entries {
			if err := encoder.Encode(entry); err != nil {
				return err
			}
		}
		return nil
	}
	return encoder.Encode(entries)
}

func apply(store *pstate.Store, args []string, r runtime) error {
	if len(args) > 1 {
		return usageError{"apply accepts one JSON argument or - for stdin"}
	}
	source := "-"
	if len(args) == 1 {
		source = args[0]
	}
	data, err := input(source, r.stdin)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var edits []applyEdit
	if err := decoder.Decode(&edits); err != nil {
		return fmt.Errorf("decode patch: %w", err)
	}
	if err := requireEOF(decoder); err != nil {
		return err
	}
	var patch pstate.Patch
	for i, edit := range edits {
		if edit.Key == "" {
			return fmt.Errorf("patch edit %d: key is required", i)
		}
		switch edit.Op {
		case "set":
			if edit.Value == nil {
				return fmt.Errorf("patch edit %d: set requires value", i)
			}
			value, err := pstate.ParseValue(edit.Value)
			if err != nil {
				return fmt.Errorf("patch edit %d: %w", i, err)
			}
			patch = patch.Set(edit.Key, value)
		case "delete":
			if edit.Value != nil {
				return fmt.Errorf("patch edit %d: delete must not include value", i)
			}
			patch = patch.Delete(edit.Key)
		default:
			return fmt.Errorf("patch edit %d: op must be set or delete", i)
		}
	}
	_, err = store.Apply(patch)
	return err
}

func stats(store *pstate.Store, args []string, r runtime) error {
	if len(args) != 0 {
		return usageError{"stats accepts no arguments"}
	}
	snapshot, err := store.Read()
	if err != nil {
		return err
	}
	return json.NewEncoder(r.stdout).Encode(struct {
		Path     string `json:"path"`
		Revision uint64 `json:"revision"`
		Count    int    `json:"count"`
	}{store.Path(), snapshot.Version(), snapshot.Len()})
}

func input(source string, stdin io.Reader) ([]byte, error) {
	if source != "-" {
		return []byte(source), nil
	}
	data, err := io.ReadAll(stdin)
	if err != nil {
		return nil, fmt.Errorf("read stdin: %w", err)
	}
	return data, nil
}

func requireEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("decode patch: multiple JSON values")
		}
		return fmt.Errorf("decode patch: trailing data: %w", err)
	}
	return nil
}
