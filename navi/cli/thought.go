package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

// Thought is the `thought` client role: CRUD operations against a running navi's
// thought queue via the gateway object surface.
//
// Usage:
//
//	{navi} thought list [--format pretty|json|yaml] [--status ...]
//	{navi} thought create "prompt" [--priority N] [--provider P] [--model M] [--mode M]
//	{navi} thought get <id> [--format pretty|json|yaml]
//	{navi} thought update <id> [--message "..."] [--priority N] [--retry]
//	{navi} thought delete <id>
func Thought(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printThoughtUsage()
		return nil
	}

	subcmd := args[0]
	rest := args[1:]

	switch subcmd {
	case "list":
		return thoughtList(rest)
	case "create":
		return thoughtCreate(rest)
	case "get":
		return thoughtGet(rest)
	case "update":
		return thoughtUpdate(rest)
	case "delete":
		return thoughtDelete(rest)
	default:
		return fmt.Errorf("unknown thought subcommand %q — use list, create, get, update, or delete", subcmd)
	}
}

// ── list ────────────────────────────────────────────────────────────────────

func thoughtList(args []string) error {
	fs := flag.NewFlagSet("thought list", flag.ExitOnError)
	format := fs.String("format", "pretty", "output format: pretty, json, yaml")
	status := fs.String("status", "", "filter by status (pending, running, complete, failed, cancelled)")
	limit := fs.Int("limit", 50, "maximum number of thoughts to show")
	url := fs.String("url", "", "navi endpoint URL")
	token := fs.String("token", "", "bearer token")

	flags, _ := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}

	endpoint, creds, err := resolveThoughtConnection(*url, *token)
	if err != nil {
		return err
	}

	query := ""
	if *status != "" {
		query = "?filter=" + *status
	}
	body, err := gatewayGet(endpoint, "/thought"+query, creds)
	if err != nil {
		return fmt.Errorf("thought list: %w", err)
	}

	var page struct {
		Objects []map[string]any `json:"objects"`
		Next    string           `json:"next"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return fmt.Errorf("thought list: decode response: %w", err)
	}

	// Apply limit.
	objs := page.Objects
	if *limit > 0 && len(objs) > *limit {
		objs = objs[:*limit]
	}

	return formatOutput(objs, *format)
}

// ── create ──────────────────────────────────────────────────────────────────

func thoughtCreate(args []string) error {
	fs := flag.NewFlagSet("thought create", flag.ExitOnError)
	priority := fs.Int("priority", 4, "priority 0-10 (0=urgent, 4=normal)")
	provider := fs.String("provider", "", "provider override")
	model := fs.String("model", "", "model override")
	mode := fs.String("mode", "", "session mode for this thought")
	url := fs.String("url", "", "navi endpoint URL")
	token := fs.String("token", "", "bearer token")

	flags, positional := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("thought create: prompt is required")
	}
	prompt := strings.Join(positional, " ")

	if *priority < 0 || *priority > 10 {
		return fmt.Errorf("thought create: priority must be 0-10")
	}

	endpoint, creds, err := resolveThoughtConnection(*url, *token)
	if err != nil {
		return err
	}

	// Enqueue through the control channel.
	payload := map[string]any{
		"action":   "enqueue",
		"prompt":   prompt,
		"priority": float64(*priority),
	}
	if *provider != "" {
		payload["provider"] = *provider
	}
	if *model != "" {
		payload["model"] = *model
	}
	if *mode != "" {
		payload["mode"] = *mode
	}

	resp, err := gatewayPost(endpoint, "/portal/control", payload, creds)
	if err != nil {
		return fmt.Errorf("thought create: %w", err)
	}
	_ = resp
	fmt.Printf("thought created (priority %d)\n", *priority)
	return nil
}

// ── get ─────────────────────────────────────────────────────────────────────

func thoughtGet(args []string) error {
	fs := flag.NewFlagSet("thought get", flag.ExitOnError)
	format := fs.String("format", "pretty", "output format: pretty, json, yaml")
	url := fs.String("url", "", "navi endpoint URL")
	token := fs.String("token", "", "bearer token")

	flags, positional := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("thought get: thought ID is required")
	}

	endpoint, creds, err := resolveThoughtConnection(*url, *token)
	if err != nil {
		return err
	}

	body, err := gatewayGet(endpoint, "/thought/"+positional[0], creds)
	if err != nil {
		return fmt.Errorf("thought get: %w", err)
	}

	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return fmt.Errorf("thought get: decode: %w", err)
	}
	return formatOutput([]map[string]any{obj}, *format)
}

// ── update ──────────────────────────────────────────────────────────────────

func thoughtUpdate(args []string) error {
	fs := flag.NewFlagSet("thought update", flag.ExitOnError)
	message := fs.String("message", "", "message to steer the running thought with")
	priority := fs.Int("priority", -1, "bump priority to this value (0-10)")
	retry := fs.Bool("retry", false, "re-queue a failed thought")
	url := fs.String("url", "", "navi endpoint URL")
	token := fs.String("token", "", "bearer token")

	flags, positional := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("thought update: thought ID is required")
	}
	id := positional[0]

	endpoint, creds, err := resolveThoughtConnection(*url, *token)
	if err != nil {
		return err
	}

	action := ""
	payload := map[string]any{}

	if *message != "" {
		action = "steer"
		payload["message"] = *message
	} else if *priority >= 0 {
		action = "bump"
		payload["priority"] = float64(*priority)
	} else if *retry {
		action = "retry"
	} else {
		return fmt.Errorf("thought update: specify --message, --priority, or --retry")
	}

	path := fmt.Sprintf("/thought/%s/%s", id, action)
	resp, err := gatewayPost(endpoint, path, payload, creds)
	if err != nil {
		return fmt.Errorf("thought update: %w", err)
	}
	_ = resp
	fmt.Printf("thought %s: %s applied\n", id, action)
	return nil
}

// ── delete ──────────────────────────────────────────────────────────────────

func thoughtDelete(args []string) error {
	fs := flag.NewFlagSet("thought delete", flag.ExitOnError)
	url := fs.String("url", "", "navi endpoint URL")
	token := fs.String("token", "", "bearer token")
	force := fs.Bool("force", false, "skip confirmation")

	flags, positional := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("thought delete: thought ID is required")
	}
	id := positional[0]

	endpoint, creds, err := resolveThoughtConnection(*url, *token)
	if err != nil {
		return err
	}

	if !*force {
		fmt.Printf("cancel thought %s? [y/N] ", id)
		var answer string
		fmt.Scanln(&answer)
		if strings.ToLower(strings.TrimSpace(answer)) != "y" {
			fmt.Println("cancelled")
			return nil
		}
	}

	path := fmt.Sprintf("/thought/%s/cancel", id)
	resp, err := gatewayPost(endpoint, path, nil, creds)
	if err != nil {
		return fmt.Errorf("thought delete: %w", err)
	}
	_ = resp
	fmt.Printf("thought %s cancelled\n", id)
	return nil
}

// ── connection helpers ──────────────────────────────────────────────────────

func resolveThoughtConnection(url, token string) (endpoint string, creds map[string]string, err error) {
	if url == "" {
		host := os.Getenv("NAVI_HOST")
		if host == "" {
			host = os.Getenv(PortalEnv)
		}
		if host == "" {
			return "", nil, fmt.Errorf("no navi address configured — set $NAVI_HOST or pass --url")
		}
		port := os.Getenv("NAVI_PORT")
		if port != "" {
			url = host + ":" + port
		} else {
			url = host
		}
	}
	ep, err := NormalizeURL(url)
	if err != nil {
		return "", nil, err
	}

	creds = map[string]string{}
	if token != "" {
		creds["Authorization"] = "Bearer " + token
	}
	return ep, creds, nil
}

// ── HTTP helpers ────────────────────────────────────────────────────────────

var httpClient = &http.Client{Timeout: 10 * time.Second}

func gatewayGet(endpoint, path string, creds map[string]string) ([]byte, error) {
	req, err := http.NewRequest("GET", endpoint+path, nil)
	if err != nil {
		return nil, err
	}
	applyAuth(req, creds)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func gatewayPost(endpoint, path string, payload any, creds map[string]string) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		blob, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(blob)
	}

	req, err := http.NewRequest("POST", endpoint+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	applyAuth(req, creds)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

func applyAuth(req *http.Request, creds map[string]string) {
	for k, v := range creds {
		req.Header.Set(k, v)
	}
}

// ── output formatting ───────────────────────────────────────────────────────

func formatOutput(objs []map[string]any, format string) error {
	switch format {
	case "json":
		return printJSON(objs)
	case "yaml":
		return printYAML(objs)
	default:
		return printPretty(objs)
	}
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printYAML(_ []map[string]any) error {
	// TODO: implement YAML output using gopkg.in/yaml.v3
	return fmt.Errorf("yaml format not yet implemented")
}

func printPretty(objs []map[string]any) error {
	if len(objs) == 0 {
		fmt.Println("no thoughts found")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSTATUS\tPRIORITY\tMODEL\tUPDATED\tPROMPT")
	for _, obj := range objs {
		id := strVal(obj, "id")
		status := strVal(obj, "status")
		prio := intVal(obj, "priority")
		model := strVal(obj, "model")
		updated := strVal(obj, "updated_at")
		prompt := truncate(strVal(obj, "prompt"), 60)
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\n", id, status, prio, model, updated, prompt)
	}
	return w.Flush()
}

func strVal(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
		return fmt.Sprintf("%v", v)
	}
	return ""
}

func intVal(m map[string]any, key string) int {
	if v, ok := m[key]; ok {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		}
	}
	return 0
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max-3] + "..."
}

func printThoughtUsage() {
	fmt.Print(`thought — manage the navi's thought queue

  thought list [flags]              list thoughts
  thought create "prompt" [flags]   create a new thought
  thought get <id> [flags]          show one thought
  thought update <id> [flags]       steer, bump, or retry a thought
  thought delete <id> [flags]       cancel a thought

Flags for all subcommands:
  --url string     navi endpoint URL (env: NAVI_HOST)
  --token string   bearer token for authentication

list flags:
  --format string  output format: pretty, json, yaml (default pretty)
  --status string  filter by status
  --limit int      maximum results (default 50)

create flags:
  --priority int   priority 0-10 (default 4)
  --provider str   provider override
  --model str      model override
  --mode str       session mode

update flags:
  --message str    message to steer with
  --priority int   bump priority to this value
  --retry          re-queue a failed thought

delete flags:
  --force          skip confirmation prompt
`)
}
