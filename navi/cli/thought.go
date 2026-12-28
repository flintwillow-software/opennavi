package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/flintwillow-software/opennavi/portal"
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

// authFlags returns the common auth/connection flags shared by all thought subcommands.
type authFlags struct {
	url       *string
	token     *string
	principal *string
	key       *string
	keyID     *string
}

func addAuthFlags(fs *flag.FlagSet) authFlags {
	return authFlags{
		url:       fs.String("url", "", "navi endpoint URL"),
		token:     fs.String("token", "", "bearer token"),
		principal: fs.String("principal", "", "principal reference for signed requests"),
		key:       fs.String("key", "", "path to Ed25519 private key PEM"),
		keyID:     fs.String("key-id", "", "key ID within the principal"),
	}
}

func (a authFlags) resolve() (string, thoughtAuth, error) {
	return resolveThoughtConnection(*a.url, *a.token, *a.principal, *a.key, *a.keyID)
}

// ── list ────────────────────────────────────────────────────────────────────

func thoughtList(args []string) error {
	fs := flag.NewFlagSet("thought list", flag.ExitOnError)
	format := fs.String("format", "pretty", "output format: pretty, json, yaml")
	status := fs.String("status", "", "filter by status (pending, running, complete, failed, cancelled)")
	limit := fs.Int("limit", 50, "maximum number of thoughts to show")
	auth := addAuthFlags(fs)

	flags, _ := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}

	endpoint, creds, err := auth.resolve()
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
	auth := addAuthFlags(fs)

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

	endpoint, creds, err := auth.resolve()
	if err != nil {
		return err
	}

	// Generate an ID for the thought (the control channel requires one).
	id := fmt.Sprintf("cli-%d", time.Now().UnixNano())

	// Enqueue through the control channel.
	payload := map[string]any{
		"action":   "enqueue",
		"id":       id,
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
	fmt.Printf("thought created: %s (priority %d)\n", id, *priority)
	return nil
}

// ── get ─────────────────────────────────────────────────────────────────────

func thoughtGet(args []string) error {
	fs := flag.NewFlagSet("thought get", flag.ExitOnError)
	format := fs.String("format", "pretty", "output format: pretty, json, yaml")
	auth := addAuthFlags(fs)

	flags, positional := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("thought get: thought ID is required")
	}

	endpoint, creds, err := auth.resolve()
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
	auth := addAuthFlags(fs)

	flags, positional := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("thought update: thought ID is required")
	}
	id := positional[0]

	endpoint, creds, err := auth.resolve()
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
	auth := addAuthFlags(fs)
	force := fs.Bool("force", false, "skip confirmation")

	flags, positional := PartitionArgs(args, fs)
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("thought delete: thought ID is required")
	}
	id := positional[0]

	endpoint, creds, err := auth.resolve()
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

// thoughtAuth carries either a bearer token or a credential source for signed requests.
type thoughtAuth struct {
	token string
	cred  portal.CredentialSource
}

func resolveThoughtConnection(url, token, principalRef, keyPath, keyID string) (endpoint string, auth thoughtAuth, err error) {
	if url == "" {
		host := os.Getenv("NAVI_HOST")
		if host == "" {
			host = os.Getenv(PortalEnv)
		}
		if host == "" {
			return "", thoughtAuth{}, fmt.Errorf("no navi address configured — set $NAVI_HOST or pass --url")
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
		return "", thoughtAuth{}, err
	}

	auth = thoughtAuth{token: token}
	if keyPath != "" {
		cred, _, cerr := Credential(token, principalRef, keyPath, keyID)
		if cerr != nil {
			return "", thoughtAuth{}, cerr
		}
		auth.cred = cred
	}
	return ep, auth, nil
}

// ── HTTP helpers ────────────────────────────────────────────────────────────

var httpClient = &http.Client{Timeout: 10 * time.Second}

func gatewayGet(endpoint, path string, auth thoughtAuth) ([]byte, error) {
	req, err := http.NewRequest("GET", endpoint+path, nil)
	if err != nil {
		return nil, err
	}
	if err := signRequest(req, path, nil, auth); err != nil {
		return nil, err
	}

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

func gatewayPost(endpoint, path string, payload any, auth thoughtAuth) ([]byte, error) {
	var bodyBytes []byte
	if payload != nil {
		var err error
		bodyBytes, err = json.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequest("POST", endpoint+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := signRequest(req, path, bodyBytes, auth); err != nil {
		return nil, err
	}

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

// signRequest applies authentication to a request. It uses the CredentialSource
// when available (Ed25519 signed requests), otherwise falls back to a bearer token.
func signRequest(req *http.Request, path string, body []byte, auth thoughtAuth) error {
	if auth.cred != nil {
		now := time.Now()
		// The gateway verifies r.URL.Path only — never the query string
		// (portal/gateway/auth.go canonicalRequest(method, r.URL.Path, ...)).
		// A caller passing "/thought?filter=pending" must therefore sign
		// "/thought": signing the query-bearing string produces a signature
		// over bytes the gateway never computes, and every request 401s
		// (NAVI-756). req.URL.Path is the exact bytes the verifier sees.
		signedPath := req.URL.Path
		if signedPath == "" {
			signedPath = strings.SplitN(path, "?", 2)[0]
		}
		cred, err := auth.cred.Credential(req.Method, signedPath, body, now)
		if err != nil {
			return fmt.Errorf("sign request: %w", err)
		}
		switch cred.Scheme {
		case portal.SchemeBearer:
			req.Header.Set("Authorization", "Bearer "+cred.Token)
		case portal.SchemeEd25519:
			// Format: Navi-Ed25519 <principal> <key-id> <unix-seconds> <base64url-sig>
			header := fmt.Sprintf("Navi-Ed25519 %s %s %d %s",
				cred.Principal.String(), cred.KeyID, cred.SignedAt,
				base64.RawURLEncoding.EncodeToString(cred.Proof))
			req.Header.Set("Authorization", header)
		}
		return nil
	}
	if auth.token != "" {
		req.Header.Set("Authorization", "Bearer "+auth.token)
	}
	return nil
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
	fmt.Fprintln(w, "ID\tSTATUS\tPRIORITY\tMODEL\tUPDATED\tRESULT\tPROMPT")
	for _, obj := range objs {
		// The gateway wraps objects as {"fields": {...}, "id": "...", "type": "..."}.
		fields := obj
		if f, ok := obj["fields"].(map[string]any); ok {
			fields = f
		}
		id := strVal(fields, "id")
		status := strVal(fields, "status")
		prio := intVal(fields, "priority")
		model := strVal(fields, "model")
		updated := strVal(fields, "updated_at")
		result := truncate(strVal(fields, "result"), 50)
		prompt := truncate(strVal(fields, "prompt"), 40)
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", id, status, prio, model, updated, result, prompt)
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
