package chaos

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
)

// ExecResult is a finished command run inside a container.
type ExecResult struct {
	Output   string
	ExitCode int
}

// ---- socket ---------------------------------------------------------------------------------

func (r *socketRuntime) Signal(ctx context.Context, c, signal string) error {
	_, err := r.do(ctx, http.MethodPost, "/containers/"+c+"/kill?signal="+url.QueryEscape(signal), nil)
	return err
}

func (r *socketRuntime) Exec(ctx context.Context, c string, cmd []string) (ExecResult, error) {
	b, err := r.do(ctx, http.MethodPost, "/containers/"+c+"/exec", map[string]any{
		"Cmd": cmd, "AttachStdout": true, "AttachStderr": true,
	})
	if err != nil {
		return ExecResult{}, err
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(b, &created); err != nil {
		return ExecResult{}, err
	}
	// Without a TTY the output is the multiplexed stream that demuxLogStream unpacks. The
	// command can outlast the client's 60s timeout (an operator reset waits for the reload),
	// so the start call is bounded by ctx alone.
	long := &socketRuntime{path: r.path, http: &http.Client{Transport: r.http.Transport}}
	out, err := long.do(ctx, http.MethodPost, "/exec/"+created.ID+"/start", map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return ExecResult{}, err
	}
	b, err = r.do(ctx, http.MethodGet, "/exec/"+created.ID+"/json", nil)
	if err != nil {
		return ExecResult{}, err
	}
	var inspect struct {
		ExitCode int `json:"ExitCode"`
	}
	if err := json.Unmarshal(b, &inspect); err != nil {
		return ExecResult{}, err
	}
	return ExecResult{Output: demuxLogStream(out), ExitCode: inspect.ExitCode}, nil
}

func (r *socketRuntime) Labels(ctx context.Context, c string) (map[string]string, error) {
	b, err := r.do(ctx, http.MethodGet, "/containers/"+c+"/json", nil)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	return doc.Config.Labels, nil
}

// ---- CLI ------------------------------------------------------------------------------------

func (r *cliRuntime) Signal(ctx context.Context, c, signal string) error {
	_, err := r.run(ctx, "kill", "-s", signal, c)
	return err
}

func (r *cliRuntime) Exec(ctx context.Context, c string, cmd []string) (ExecResult, error) {
	out, err := exec.CommandContext(ctx, r.bin, append([]string{"exec", c}, cmd...)...).CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// The command ran and failed: that is a result, not a runtime error.
		return ExecResult{Output: string(out), ExitCode: exitErr.ExitCode()}, nil
	}
	if err != nil {
		return ExecResult{}, err
	}
	return ExecResult{Output: string(out)}, nil
}

func (r *cliRuntime) Labels(ctx context.Context, c string) (map[string]string, error) {
	out, err := r.run(ctx, "inspect", "-f", "{{json .Config.Labels}}", c)
	if err != nil {
		return nil, err
	}
	labels := map[string]string{}
	if strings.TrimSpace(out) == "null" {
		return labels, nil
	}
	return labels, json.Unmarshal([]byte(out), &labels)
}

// ---- no runtime -----------------------------------------------------------------------------

func (r noRuntime) Signal(context.Context, string, string) error { return r.err() }
func (r noRuntime) Exec(context.Context, string, []string) (ExecResult, error) {
	return ExecResult{}, r.err()
}
func (r noRuntime) Labels(context.Context, string) (map[string]string, error) { return nil, r.err() }
