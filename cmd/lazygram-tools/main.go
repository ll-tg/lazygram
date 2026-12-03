package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ll-tg/lazygram/lazygram/security"
)

const schemaURL = "https://raw.githubusercontent.com/ll-tg/api/main/api.min.json"

type schema struct {
	Version     string          `json:"version"`
	ReleaseDate string          `json:"release_date"`
	Changelog   string          `json:"changelog"`
	Source      string          `json:"source"`
	SourceSHA   string          `json:"source_sha256"`
	Methods     json.RawMessage `json:"methods"`
	Types       json.RawMessage `json:"types"`
}

type field struct {
	Name        string
	Types       []string
	Required    bool
	Description string
}

type item struct {
	Name        string
	Href        string
	Description string
	Returns     []string
	Subtypes    []string
	SubtypeOf   []string
	Fields      []field
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	if os.Args[1] == "--help" || os.Args[1] == "-h" {
		usage()
		return
	}
	if len(os.Args) > 2 && (os.Args[2] == "--help" || os.Args[2] == "-h") {
		usage()
		return
	}
	var err error
	switch os.Args[1] {
	case "check-api":
		err = checkAPI(os.Args[2:])
	case "generate":
		err = generate(os.Args[2:])
	case "check-toolchain":
		err = checkToolchain()
	case "update-api":
		err = updateAPI(os.Args[2:])
	case "policy-check":
		err = policyCheck(os.Args[2:])
	case "release-gate":
		err = releaseGate(os.Args[2:])
	case "security-audit":
		err = securityAudit(os.Args[2:])
	case "stability-smoke":
		err = stabilitySmoke(os.Args[2:])
	case "crash-recovery-smoke":
		err = crashRecoverySmoke(os.Args[2:])
	case "soak-test":
		err = soakTest(os.Args[2:])
	case "test-language-isolation":
		err = testLanguageIsolation(os.Args[2:])
	case "systemd-install":
		err = systemdInstall(os.Args[2:])
	case "systemd-rolling-deploy":
		err = systemdRollingDeploy(os.Args[2:])
	case "systemd-tls-renew":
		err = systemdTLSRenew(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		var exitErr *toolExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.code)
		}
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: lazygram-tools {check-api|generate|check-toolchain|update-api|policy-check|release-gate|security-audit|stability-smoke|crash-recovery-smoke|soak-test|test-language-isolation|systemd-install|systemd-rolling-deploy|systemd-tls-renew} [options]")
}

func policyArg(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return ""
}

func policyCheck(args []string) error {
	policyPath := policyArg(args, "--policy")
	inputPath := policyArg(args, "--input")
	if policyPath == "" || inputPath == "" {
		return errors.New("policy-check requires --policy FILE and --input FILE")
	}
	policy, err := os.ReadFile(policyPath)
	if err != nil {
		return fmt.Errorf("read policy: %w", err)
	}
	input, err := os.ReadFile(inputPath)
	if err != nil {
		return fmt.Errorf("read input: %w", err)
	}
	if !json.Valid(input) {
		return errors.New("policy-check input must be valid JSON")
	}
	manager := security.NewLuaPolicyManager()
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), manager.Timeout)
	defer cancel()
	if err := manager.Reload(ctx, policy); err != nil {
		return err
	}
	transformed, err := manager.Transform(ctx, input)
	if err != nil {
		return err
	}
	middleware, err := manager.Middleware(ctx, transformed)
	if err != nil {
		return err
	}
	route, err := manager.Route(ctx, transformed)
	if err != nil {
		return err
	}
	authorized, err := manager.Authorize(ctx, "telegram", "telegram.receive", transformed)
	if err != nil {
		return err
	}
	rate, err := manager.Rate(ctx, transformed)
	if err != nil {
		return err
	}
	rich, richErr := manager.RenderRichMessage(ctx, transformed)
	result := map[string]any{
		"transformed": json.RawMessage(transformed),
		"middleware":  middleware,
		"route":       route,
		"authorized":  authorized,
		"rate":        rate,
	}
	if richErr == nil {
		result["rich_message"] = json.RawMessage(rich)
	} else {
		result["rich_message_error"] = richErr.Error()
	}
	encoded, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}

func urlArg(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--url" {
			return args[i+1]
		}
	}
	return schemaURL
}

func fetch(url string) (schema, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return schema{}, err
	}
	req.Header.Set("User-Agent", "lazygram-schema-tool/1")
	client := &http.Client{Timeout: 60 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return schema{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return schema{}, fmt.Errorf("schema fetch failed: %s", res.Status)
	}
	var value schema
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&value); err != nil {
		return schema{}, fmt.Errorf("decode remote schema: %w", err)
	}
	return value, nil
}

func collection(raw json.RawMessage) ([]item, error) {
	var array []map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) > 0 && bytes.TrimSpace(raw)[0] == '[' {
		if err := json.Unmarshal(raw, &array); err != nil {
			return nil, err
		}
	} else {
		var object map[string]map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(object))
		for key := range object {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			value := object[key]
			if _, ok := value["name"]; !ok {
				value["name"] = json.RawMessage(strconv.Quote(key))
			}
			array = append(array, value)
		}
	}
	items := make([]item, 0, len(array))
	for _, value := range array {
		var name string
		if err := json.Unmarshal(value["name"], &name); err != nil {
			return nil, fmt.Errorf("schema item name: %w", err)
		}
		var href string
		_ = json.Unmarshal(value["href"], &href)
		itemDescription := description(value["description"])
		returns := stringList(value["returns"])
		subtypes := stringList(value["subtypes"])
		subtypeOf := stringList(value["subtype_of"])
		var rawFields []map[string]json.RawMessage
		if raw := value["fields"]; len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &rawFields); err != nil {
				return nil, fmt.Errorf("%s fields: %w", name, err)
			}
		}
		fields := make([]field, 0, len(rawFields))
		for _, rawField := range rawFields {
			var current field
			if err := json.Unmarshal(rawField["name"], &current.Name); err != nil {
				return nil, err
			}
			var types []string
			if rawTypes := rawField["types"]; len(rawTypes) > 0 {
				_ = json.Unmarshal(rawTypes, &types)
			}
			current.Types = types
			_ = json.Unmarshal(rawField["required"], &current.Required)
			current.Description = description(rawField["description"])
			fields = append(fields, current)
		}
		items = append(items, item{Name: name, Href: href, Description: itemDescription, Returns: returns, Subtypes: subtypes, SubtypeOf: subtypeOf, Fields: fields})
	}
	return items, nil
}

func description(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var paragraphs []string
	if json.Unmarshal(raw, &paragraphs) == nil {
		return strings.Join(paragraphs, "\n\n")
	}
	return ""
}

func stringList(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var values []string
	if json.Unmarshal(raw, &values) != nil {
		return nil
	}
	return values
}

func checkAPI(args []string) error {
	value, err := fetch(urlArg(args))
	if err != nil {
		return err
	}
	if _, err := collection(value.Methods); err != nil {
		return fmt.Errorf("methods: %w", err)
	}
	if _, err := collection(value.Types); err != nil {
		return fmt.Errorf("types: %w", err)
	}
	if value.Version == "" {
		return errors.New("remote schema has no Bot API version")
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--expect-version=") && value.Version != strings.TrimPrefix(arg, "--expect-version=") {
			return fmt.Errorf("remote schema version mismatch: expected=%q actual=%q", strings.TrimPrefix(arg, "--expect-version="), value.Version)
		}
		if strings.HasPrefix(arg, "--expect-sha256=") && !strings.EqualFold(value.SourceSHA, strings.TrimPrefix(arg, "--expect-sha256=")) {
			return fmt.Errorf("remote schema SHA-256 mismatch: expected=%q actual=%q", strings.TrimPrefix(arg, "--expect-sha256="), value.SourceSHA)
		}
	}
	fmt.Printf("remote schema %s: valid\n", value.Version)
	return nil
}

func quote(value string) string { return strconv.Quote(value) }

func generate(args []string) error {
	value, err := fetch(urlArg(args))
	if err != nil {
		return err
	}
	methods, err := collection(value.Methods)
	if err != nil {
		return err
	}
	types, err := collection(value.Types)
	if err != nil {
		return err
	}
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	out := filepath.Join(root, "crates", "lazygram-core", "generated")
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	var goMethods strings.Builder
	goMethods.WriteString("// Code generated from the remote ll-tg/api schema; DO NOT EDIT.\npackage bridge\n\nvar generatedMethods = [...]string{\n")
	for _, method := range methods {
		fmt.Fprintf(&goMethods, "\t%s,\n", quote(method.Name))
	}
	goMethods.WriteString("}\n")
	if err := atomicWrite(filepath.Join(root, "lazygram", "bridge", "generated_methods.go"), []byte(goMethods.String()), 0o644); err != nil {
		return err
	}
	var rust strings.Builder
	rust.WriteString("// Code generated from the remote ll-tg/api schema; DO NOT EDIT.\npub const API_METHODS: &[&str] = &[\n")
	for _, method := range methods {
		fmt.Fprintf(&rust, "    %s,\n", quote(method.Name))
	}
	rust.WriteString("];\npub const API_PARAMETERS: &[(&str, &str)] = &[\n")
	for _, method := range methods {
		for _, current := range method.Fields {
			fmt.Fprintf(&rust, "    (%s, %s),\n", quote(method.Name), quote(current.Name))
		}
	}
	rust.WriteString("];\npub const API_REQUIRED_PARAMETERS: &[(&str, &str)] = &[\n")
	for _, method := range methods {
		for _, current := range method.Fields {
			if current.Required {
				fmt.Fprintf(&rust, "    (%s, %s),\n", quote(method.Name), quote(current.Name))
			}
		}
	}
	rust.WriteString("];\n")
	if err := atomicWrite(filepath.Join(out, "api_methods.rs"), []byte(rust.String()), 0o644); err != nil {
		return err
	}
	fmt.Printf("generated from %s: %d methods, %d parameters, %d types, %d fields\n", urlArg(args), len(methods), parameterCount(methods), len(types), fieldCount(types))
	return nil
}

func parameterCount(items []item) int {
	total := 0
	for _, value := range items {
		total += len(value.Fields)
	}
	return total
}

func fieldCount(items []item) int { return parameterCount(items) }

func atomicWrite(path string, content []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".lazygram-atomic-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func checkToolchain() error {
	checks := []struct {
		name, command, versionArgs, pattern, expected string
	}{
		{"go", "go", "version", `go version go([0-9]+\.[0-9]+\.[0-9]+)`, "1.27.4"},
		{"rust", "rustc", "--version", `rustc ([0-9]+\.[0-9]+\.[0-9]+)`, "1.100.1"},
		{"lua", "lua5.5", "--version", `Lua ([0-9]+\.[0-9]+\.[0-9]+)`, "5.5.1"},
	}
	failed := false
	for _, check := range checks {
		path, err := exec.LookPath(check.command)
		actual := "unavailable"
		if err == nil {
			output, runErr := exec.Command(path, check.versionArgs).CombinedOutput()
			if runErr != nil && check.command == "lua5.5" {
				output, runErr = exec.Command(path, "-v").CombinedOutput()
			}
			if runErr == nil {
				if match := regexp.MustCompile(check.pattern).FindStringSubmatch(string(output)); len(match) == 2 {
					actual = match[1]
				}
			}
		}
		status := "OK"
		if actual != check.expected {
			status, failed = "FAIL", true
		}
		fmt.Printf("%s: expected %s, found %s [%s]\n", check.name, check.expected, actual, status)
	}
	if failed {
		return errors.New("toolchain version check failed")
	}
	return nil
}

func updateAPI(args []string) error {
	watch := false
	for _, arg := range args {
		watch = watch || arg == "--watch"
	}
	run := func() error {
		if err := checkAPI([]string{"--url", urlArg(args)}); err != nil {
			return err
		}
		return generate(args)
	}
	if !watch {
		return run()
	}
	interval := time.Hour
	if value := os.Getenv("LAZYGRAM_API_POLL_SECONDS"); value != "" {
		if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
			interval = time.Duration(seconds) * time.Second
		}
	}
	for {
		if err := run(); err != nil {
			return err
		}
		time.Sleep(interval)
	}
}
