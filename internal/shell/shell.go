// Package shell runs kubectl commands typed in the UI against a management or a workload cluster.
//
// No system shell is involved: the command line is split into arguments (quotes are honoured) and kubectl is
// started directly, with a kubeconfig written to a private temporary directory and a minimal environment. What a
// user may run depends on their role (Level); the flags that would point kubectl at other credentials, or at files
// of the hub, are refused for everyone. Interactive and long-running commands (edit, exec -it, port-forward, logs -f,
// get -w…) are refused too: each command runs once, with a timeout, and its output is returned.
package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Level is what a user may do in the shell.
type Level int

const (
	Read    Level = iota // get, describe, logs, top, events…
	Operate              // + scale, rollout, cordon, uncordon, drain, label, annotate
	Admin                // + every other non-interactive command (apply, delete, patch, exec, run…)
)

func (l Level) String() string { return [...]string{"read", "operate", "admin"}[l] }

// Policy tunes the checks for a cluster.
type Policy struct {
	Level Level
	// LogsNamespaces, when set, limits "kubectl logs" at the Read level to these namespaces (workload clusters:
	// viewers read the logs of kube-system only, as in the Logs panel).
	LogsNamespaces []string
}

// Denied is the error of a refused command (the server answers 403).
type Denied struct{ Msg string }

func (e *Denied) Error() string { return e.Msg }

func deny(format string, a ...any) error { return &Denied{Msg: fmt.Sprintf(format, a...)} }

// Split turns a command line into arguments: spaces separate them, single and double quotes group them, a
// backslash escapes the next character. A leading "kubectl" (or its usual alias "k") is dropped. Shell operators are refused: there is
// no shell (the UI filters the output with "| grep" itself before it sends the command).
func Split(line string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inArg, quote := false, rune(0)
	rs := []rune(strings.TrimSpace(line))
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(rs) {
				i++
				cur.WriteRune(rs[i])
			} else {
				cur.WriteRune(c)
			}
		case c == '\'' || c == '"':
			quote, inArg = c, true
		case c == '\\' && i+1 < len(rs):
			i++
			cur.WriteRune(rs[i])
			inArg = true
		case c == ' ' || c == '\t' || c == '\n':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		case strings.ContainsRune("|;&<>`$", c):
			return nil, deny("%q is a shell operator: this is not a shell, only kubectl commands run here (the console filters the output with \"| grep text\")", string(c))
		default:
			cur.WriteRune(c)
			inArg = true
		}
	}
	if quote != 0 {
		return nil, deny("unterminated quote")
	}
	if inArg {
		args = append(args, cur.String())
	}
	if len(args) > 0 && (args[0] == "kubectl" || args[0] == "k") {
		args = args[1:]
	}
	if len(args) == 0 {
		return nil, deny("type a kubectl command, e.g. get pods -A")
	}
	if len(args) > 64 {
		return nil, deny("too many arguments")
	}
	return args, nil
}

// Flags that take a value in the next argument (when written without "="): needed to find the subcommand and
// the namespace. Unknown flags are assumed to be boolean.
var valueFlags = map[string]bool{
	"-n": true, "--namespace": true, "-l": true, "--selector": true, "-o": true, "--output": true, "-c": true, "--container": true,
	"--field-selector": true, "--sort-by": true, "--tail": true, "--since": true, "--since-time": true, "--template": true,
	"-f": true, "--filename": true, "-k": true, "--kustomize": true, "--replicas": true, "--timeout": true, "--request-timeout": true,
	"--image": true, "--type": true, "--port": true, "--target-port": true, "--name": true, "--to-revision": true, "--for": true,
	"-p": true, "--patch": true, "--grace-period": true, "--field-manager": true, "--containers": true, "--max-log-requests": true,
	"--pod-running-timeout": true, "--chunk-size": true, "--show-labels": false, "-L": true, "--label-columns": true, "--subresource": true,
	"--from-literal": true, "--from-file": true, "--from-env-file": true, "--env": true, "--overrides": true, "--cert": true, "--key": true,
	"--raw": true, "-v": true, "--v": true, "--profile": true, "--profile-output": true, "--as": true, "--as-group": true, "--as-uid": true,
	"--kubeconfig": true, "--context": true, "--cluster": true, "--user": true, "-s": true, "--server": true, "--token": true,
	"--certificate-authority": true, "--client-certificate": true, "--client-key": true, "--cache-dir": true, "--tls-server-name": true,
	"--username": true, "--password": true, "--log-file": true, "--log-dir": true,
}

// Global flags nobody may use: they would point kubectl at other credentials, another identity, or hub files.
var forbiddenFlags = map[string]string{
	"--kubeconfig": "the console chooses the cluster", "--context": "the console chooses the cluster", "--cluster": "the console chooses the cluster",
	"--user": "the console chooses the credentials", "-s": "the console chooses the cluster", "--server": "the console chooses the cluster",
	"--token": "the console chooses the credentials", "--username": "the console chooses the credentials", "--password": "the console chooses the credentials",
	"--as": "impersonation is not allowed", "--as-group": "impersonation is not allowed", "--as-uid": "impersonation is not allowed",
	"--certificate-authority": "the console chooses the credentials", "--client-certificate": "the console chooses the credentials",
	"--client-key": "the console chooses the credentials", "--insecure-skip-tls-verify": "TLS checks stay on", "--tls-server-name": "the console chooses the cluster",
	"--cache-dir": "files of the hub", "--log-file": "files of the hub", "--log-dir": "files of the hub", "--profile-output": "files of the hub",
	"--kustomize": "local directories of the hub", "-k": "local directories of the hub", "--from-file": "files of the hub",
	"--from-env-file": "files of the hub", "--env-file": "files of the hub", "--stdin": "interactive commands are not supported",
	"--tty": "interactive commands are not supported", "-i": "interactive commands are not supported", "-t": "interactive commands are not supported",
	"-it": "interactive commands are not supported", "-ti": "interactive commands are not supported", "--watch": "watching is not supported: run the command again",
	"-w": "watching is not supported: run the command again", "--watch-only": "watching is not supported: run the command again",
	"-v": "verbose logs may show credentials", "--v": "verbose logs may show credentials", "--vmodule": "verbose logs may show credentials",
}

// Commands nobody may run here, with the reason.
var forbiddenCmds = map[string]string{
	"config":       "it would show the credentials of the console",
	"proxy":        "long-running commands are not supported",
	"port-forward": "long-running commands are not supported",
	"attach":       "interactive commands are not supported",
	"edit":         "interactive commands are not supported: use get -o yaml, then apply or patch",
	"cp":           "it reads and writes files of the hub",
	"plugin":       "plugins are not available",
	"completion":   "not useful here",
	"kustomize":    "it reads local directories of the hub",
	"alpha":        "alpha commands are not available",
	"krew":         "plugins are not available",
}

var readCmds = map[string]bool{"get": true, "describe": true, "logs": true, "top": true, "explain": true, "api-resources": true,
	"api-versions": true, "version": true, "cluster-info": true, "events": true, "auth": true}
var operateCmds = map[string]bool{"scale": true, "rollout": true, "cordon": true, "uncordon": true, "drain": true, "label": true, "annotate": true}

// Parsed is a checked command.
type Parsed struct {
	Args      []string
	Command   string // subcommand: get, apply…
	Namespace string // -n value, if any
	AllNS     bool
}

// Check parses args and refuses what the policy does not allow.
func Check(args []string, p Policy) (*Parsed, error) {
	out := &Parsed{Args: args}
	var words []string // non-flag arguments
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			words = append(words, a)
			continue
		}
		if a == "--" { // what follows goes to a container (exec, run, debug)
			words = append(words, args[i+1:]...)
			break
		}
		name, val, hasVal := strings.Cut(a, "=")
		// A short flag with its value attached: -nkube-system, -oyaml, -ojsonpath={.x}.
		if len(a) > 2 && a[1] != '-' && valueFlags[a[:2]] {
			name, val, hasVal = a[:2], strings.TrimPrefix(a[2:], "="), true
		}
		if why, bad := forbiddenFlags[name]; bad {
			return nil, deny("%s is not allowed: %s", name, why)
		}
		if !hasVal && valueFlags[name] && i+1 < len(args) {
			i++
			val = args[i]
		}
		switch name {
		case "-n", "--namespace":
			out.Namespace = val
		case "-A", "--all-namespaces":
			out.AllNS = true
		case "-f", "--filename":
			if len(words) > 0 && words[0] == "logs" {
				return nil, deny("logs -f (follow) is not supported: use the Logs panel, which can follow")
			}
			if !strings.HasPrefix(val, "https://") && !strings.HasPrefix(val, "http://") {
				return nil, deny("-f %s: only http(s) URLs are allowed (no files of the hub); paste manifests in the console's YAML apply instead", val)
			}
		case "--follow":
			return nil, deny("logs --follow is not supported: use the Logs panel, which can follow")
		case "--raw":
			if p.Level < Admin {
				return nil, deny("--raw needs the admin role")
			}
		}
	}
	if len(words) == 0 {
		return nil, deny("no kubectl command given")
	}
	out.Command = words[0]
	if why, bad := forbiddenCmds[out.Command]; bad {
		return nil, deny("kubectl %s is not available: %s", out.Command, why)
	}
	need := Admin
	switch {
	case readCmds[out.Command]:
		need = Read
	case out.Command == "rollout" && len(words) > 1 && (words[1] == "status" || words[1] == "history"):
		need = Read
	case operateCmds[out.Command]:
		need = Operate
	}
	if p.Level < need {
		return nil, deny("kubectl %s needs the %s role (yours: %s)", out.Command, map[Level]string{Operate: "operator", Admin: "admin"}[need], roleName(p.Level))
	}
	// Secrets hold credentials: admins only, whatever the command.
	if p.Level < Admin {
		for _, w := range words[1:] {
			if strings.Contains(strings.ToLower(w), "secret") {
				return nil, deny("Secrets need the admin role")
			}
		}
	}
	if out.Command == "logs" && p.Level == Read && len(p.LogsNamespaces) > 0 {
		ns := out.Namespace
		if ns == "" {
			ns = "default"
		}
		ok := false
		for _, n := range p.LogsNamespaces {
			ok = ok || n == ns
		}
		if !ok {
			return nil, deny("Your role shows the logs of %s only: operator required for %s", strings.Join(p.LogsNamespaces, ", "), ns)
		}
	}
	return out, nil
}

func roleName(l Level) string {
	return map[Level]string{Read: "viewer", Operate: "operator", Admin: "admin"}[l]
}

// Result is the output of a command.
type Result struct {
	Command   string `json:"command"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exitCode"`
	Duration  int64  `json:"durationMs"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Limits of one command.
var (
	Timeout   = 30 * time.Second
	MaxOutput = 1 << 20
)

// ErrNoKubectl: kubectl is not installed where the console runs.
var ErrNoKubectl = errors.New("kubectl is not installed where the console runs (set KUBECTL to its path)")

// Binary returns the kubectl to run: $KUBECTL, else kubectl in the PATH.
func Binary() (string, error) {
	if b := os.Getenv("KUBECTL"); b != "" {
		return b, nil
	}
	b, err := exec.LookPath("kubectl")
	if err != nil {
		return "", ErrNoKubectl
	}
	return b, nil
}

// capped keeps the first max bytes written to it.
type capped struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room < len(p) {
		c.truncated = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

// Run runs kubectl with args against the cluster of kubeconfig.
func Run(ctx context.Context, kubeconfig []byte, args []string) (*Result, error) {
	bin, err := Binary()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "kubectl-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	kc := filepath.Join(dir, "config")
	if err := os.WriteFile(kc, kubeconfig, 0o600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	full := append([]string{"--request-timeout=25s"}, args...)
	cmd := exec.CommandContext(ctx, bin, full...)
	// A minimal environment: never the console's own variables (they may hold secrets).
	cmd.Env = []string{"KUBECONFIG=" + kc, "HOME=" + dir, "PATH=" + os.Getenv("PATH"), "KUBECTL_KUBERC=false", "TERM=dumb", "NO_COLOR=1"}
	cmd.Dir = dir
	stdout, stderr := &capped{max: MaxOutput}, &capped{max: MaxOutput / 4}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	start := time.Now()
	err = cmd.Run()
	res := &Result{Command: "kubectl " + strings.Join(args, " "), Stdout: stdout.buf.String(), Stderr: stderr.buf.String(),
		Duration: time.Since(start).Milliseconds(), Truncated: stdout.truncated || stderr.truncated}
	var ee *exec.ExitError
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		res.ExitCode = -1
		res.Stderr += fmt.Sprintf("\n(stopped after %s)", Timeout)
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
	case err != nil:
		return nil, err
	}
	return res, nil
}
