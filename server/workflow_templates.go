package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	ws "github.com/scitq/scitq/server/websocket"

	pb "github.com/scitq/scitq/gen/taskqueuepb"
	"github.com/scitq/scitq/server/config"
	"google.golang.org/protobuf/proto"
	emptypb "google.golang.org/protobuf/types/known/emptypb"
)

// folderSegmentRe matches a single valid segment of a template folder
// path: alphanumerics, space, underscore, dot, hyphen. "/" is the
// separator and is not part of a segment.
var folderSegmentRe = regexp.MustCompile(`^[A-Za-z0-9 _.-]+$`)

// normalizeFolderPath canonicalizes a template folder path. Returns the
// cleaned path and an error when a segment contains disallowed
// characters or is empty. Empty input (and "/" and "///") all collapse
// to the root (empty string).
func normalizeFolderPath(raw string) (string, error) {
	s := strings.Trim(raw, "/")
	if s == "" {
		return "", nil
	}
	segs := strings.Split(s, "/")
	for _, seg := range segs {
		if seg == "" {
			return "", fmt.Errorf("folder path contains empty segment: %q", raw)
		}
		if !folderSegmentRe.MatchString(seg) {
			return "", fmt.Errorf("folder segment %q contains disallowed characters (allowed: letters, digits, space, _, ., -)", seg)
		}
	}
	return strings.Join(segs, "/"), nil
}

func (s *taskQueueServer) UpdateTemplateRun(ctx context.Context, req *pb.UpdateTemplateRunRequest) (*pb.Ack, error) {
	if req.TemplateRunId == 0 {
		return &pb.Ack{Success: false}, fmt.Errorf("template_run_id is required")
	}

	query := "UPDATE template_run SET"
	args := []any{}
	sets := []string{}
	i := 1

	if req.WorkflowId != nil {
		sets = append(sets, fmt.Sprintf("workflow_id = $%d", i))
		args = append(args, *req.WorkflowId)
		i++
	}
	if req.ErrorMessage != nil {
		sets = append(sets, fmt.Sprintf("error_message = $%d", i))
		args = append(args, *req.ErrorMessage)
		i++
	}
	if req.ModulePins != nil {
		sets = append(sets, fmt.Sprintf("module_pins = $%d::jsonb", i))
		args = append(args, *req.ModulePins)
		i++
	}

	if len(sets) == 0 {
		return &pb.Ack{Success: false}, fmt.Errorf("no fields to update")
	}

	query += " " + strings.Join(sets, ", ") + fmt.Sprintf(" WHERE template_run_id = $%d", i)
	args = append(args, req.TemplateRunId)

	_, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to update template_run: %w", err)
	}

	return &pb.Ack{Success: true}, nil
}

func (s *taskQueueServer) scriptRunner(
	ctx context.Context,
	scriptPath string,
	mode string, // "metadata", "params", or "run"
	paramJSON string, // only used for "run"
	templateRunID int32, // only used for "run"
	authToken string, // extracted from context
	extendWorkflowID int32, // only used for "run"; 0 = create new workflow
	retryFailedOnly bool, // only used for "run" with extendWorkflowID != 0
) (stdout string, stderr string, exitCode int, err error) {
	// Extract --no-recruiters suffix if present
	noRecruiters := strings.HasSuffix(mode, "_no_recruiters")
	if noRecruiters {
		mode = strings.TrimSuffix(mode, "_no_recruiters")
	}

	// Large param-JSON payloads (e.g. a `text` param holding a
	// list of thousands of sample URIs) blow past Linux's per-argv-entry
	// limit (~128 KB) long before the total ARG_MAX (~2 MB). Spill the
	// JSON to a temp file when it's non-trivial in size and pass a
	// `--values-file` path instead, which both yaml_runner.py and
	// runner.py understand. The file is cleaned up after the script
	// finishes via the deferred unlink below.
	const valuesArgvThreshold = 64 * 1024 // 64 KB — generous, well below per-arg limit
	var valuesFile string
	useValuesFile := len(paramJSON) > valuesArgvThreshold
	if useValuesFile {
		f, ferr := os.CreateTemp("", "scitq_values_*.json")
		if ferr != nil {
			return "", "", -1, fmt.Errorf("scriptRunner: cannot create values temp file: %w", ferr)
		}
		if _, werr := f.WriteString(paramJSON); werr != nil {
			f.Close()
			os.Remove(f.Name())
			return "", "", -1, fmt.Errorf("scriptRunner: cannot write values temp file: %w", werr)
		}
		f.Close()
		// 0o644 so the dropped-privileges script-runner user can read it.
		if err := os.Chmod(f.Name(), 0o644); err != nil {
			log.Printf("⚠️ scriptRunner: chmod 0644 on values file failed: %v", err)
		}
		valuesFile = f.Name()
		defer os.Remove(valuesFile)
	}

	// valuesArgs is what gets appended where `--values <JSON>` used to
	// live. Either inlines the JSON (small payloads) or points at the
	// temp file (large payloads). Empty when the mode doesn't take a
	// values payload.
	var valuesArgs []string
	if useValuesFile {
		valuesArgs = []string{"--values-file", valuesFile}
	} else if paramJSON != "" {
		valuesArgs = []string{"--values", paramJSON}
	}

	// extendArgs carries the "extend an existing workflow" opt-in to the
	// runner (only meaningful for run/yaml_run modes).
	var extendArgs []string
	if extendWorkflowID != 0 {
		extendArgs = append(extendArgs, "--extend-workflow", fmt.Sprintf("%d", extendWorkflowID))
		if retryFailedOnly {
			extendArgs = append(extendArgs, "--retry-failed-only")
		}
	}

	var args []string
	switch mode {
	case "metadata":
		args = []string{scriptPath, "--metadata"}
	case "params":
		args = []string{scriptPath, "--params"}
	case "run":
		args = []string{scriptPath}
		args = append(args, valuesArgs...)
		if noRecruiters {
			args = append(args, "--no-recruiters")
		}
		args = append(args, extendArgs...)
	case "yaml_params":
		args = []string{"-m", "scitq2.yaml_runner", scriptPath, "--params"}
	case "yaml_run":
		args = []string{"-m", "scitq2.yaml_runner", scriptPath}
		args = append(args, valuesArgs...)
		if noRecruiters {
			args = append(args, "--no-recruiters")
		}
		args = append(args, extendArgs...)
	default:
		return "", "", -1, fmt.Errorf("unknown mode: %q", mode)
	}

	// Block until the venv bootstrap (server startup goroutine in server.go)
	// has finished installing scitq2 into the venv. Without this the script
	// invocation below races against `pip install --upgrade` and fails with
	// ModuleNotFoundError on every retry the caller does inside the
	// bootstrap window — costing 30+s of UploadTemplate retries per test
	// run on a fresh venv. Honors the request context so an early-cancelled
	// upload doesn't deadlock here.
	if s.pythonReady != nil {
		select {
		case <-s.pythonReady:
		case <-ctx.Done():
			return "", "", -1, fmt.Errorf("scriptRunner: aborted waiting for python venv readiness: %w", ctx.Err())
		}
	}

	venvPython := filepath.Join(s.cfg.Scitq.ScriptVenv, "bin", "python")
	cmd := exec.CommandContext(ctx, venvPython, args...)

	// 🌍 Inject environment variables
	serverName := s.cfg.Scitq.ServerFQDN
	if serverName == "" {
		serverName = "localhost"
	}
	env := []string{
		fmt.Sprintf("SCITQ_SERVER=%s:%d", serverName, s.cfg.Scitq.Port),
		fmt.Sprintf("SCITQ_TOKEN=%s", authToken),
		fmt.Sprintf("SCITQ_SCRIPT_ROOT=%s", s.cfg.Scitq.ScriptRoot),
	}
	if templateRunID != 0 {
		env = append(env, fmt.Sprintf("SCITQ_TEMPLATE_RUN_ID=%d", templateRunID))
	}
	if len(s.sslCertificatePEM) > 0 {
		env = append(env, fmt.Sprintf("SCITQ_SSL_CERTIFICATE=%s", s.sslCertificatePEM))
	}
	cmd.Env = append(os.Environ(), env...)

	// 🔒 Drop privileges if configured
	if userName := s.cfg.Scitq.ScriptRunnerUser; userName != "" {
		currentUser, err := user.Current()
		if err != nil {
			return "", "", -1, fmt.Errorf("cannot get current user: %w", err)
		}

		if currentUser.Username != userName {
			if os.Geteuid() != 0 {
				log.Printf("⚠️ script_runner_user is set to a different user as the current running user and server is not run as root")
				return "", "", -1, fmt.Errorf("cannot change to user %q because the server is not run as root", userName)
			}
			u, err := user.Lookup(userName)
			if err != nil {
				return "", "", -1, fmt.Errorf("failed to look up user %q: %w", userName, err)
			}
			uid, err := strconv.Atoi(u.Uid)
			if err != nil {
				return "", "", -1, fmt.Errorf("invalid UID for user %q: %w", userName, err)
			}
			gid, err := strconv.Atoi(u.Gid)
			if err != nil {
				return "", "", -1, fmt.Errorf("invalid GID for user %q: %w", userName, err)
			}

			// Build supplementary groups (at least 'docker')
			var supGroups []uint32
			if grp, err := user.LookupGroup("docker"); err == nil {
				if dockerGID, err := strconv.Atoi(grp.Gid); err == nil {
					supGroups = append(supGroups, uint32(dockerGID))
				} else {
					log.Printf("⚠️ cannot parse docker group GID: %v", err)
				}
			} else {
				log.Printf("⚠️ cannot find 'docker' group: %v", err)
			}

			cmd.SysProcAttr = &syscall.SysProcAttr{
				Credential: &syscall.Credential{
					Uid:    uint32(uid),
					Gid:    uint32(gid),
					Groups: supGroups,
				},
			}
		}
	}

	//// 🧪 Sanity check: can we exec the Python interpreter at all?
	//checkCmd := exec.Command(s.cfg.Scitq.ScriptInterpreter, "-c", "print('SCITQ_PYTHON_OK')")
	//checkCmd.Env = cmd.Env // Use same environment
	//checkCmd.SysProcAttr = cmd.SysProcAttr
	//checkOut, checkErr := checkCmd.CombinedOutput()
	//if checkErr != nil {
	//	return "", "", -1, fmt.Errorf("sanity check failed: cannot exec Python interpreter (%s): %v\nOutput: %s", s.cfg.Scitq.ScriptInterpreter, checkErr, string(checkOut))
	//}
	//log.Printf("Sanity check passes: %s", checkOut)

	if err := os.Chmod(scriptPath, 0o755); err != nil {
		log.Printf("⚠️ Failed to chmod +x on temp script: %v", err)
	}

	// 🖨️ Capture output
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	log.Printf("scriptRunner: launching %s with args %v as %s", cmd.Path, cmd.Args, s.cfg.Scitq.ScriptRunnerUser)
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				log.Printf("scriptRunner: killed by context: %v", err)
			} else {
				log.Printf("scriptRunner: non-ExitError (%T): %v", err, err)
			}
			return "", "", -1, fmt.Errorf("scriptRunner: command failed to run: %w", err)
		}
	} else {
		exitCode = 0
	}

	return outBuf.String(), errBuf.String(), exitCode, nil
}

func transformParamSchema(rawJSON string, cfg config.Config) (string, error) {
	// The struct must list every field the Python schema() emits.
	// Anything omitted here is dropped on the round-trip through
	// json.Unmarshal / json.MarshalIndent — that's how the earlier
	// `requires` regression happened. Keep this in lockstep with
	// `Params.schema()` in python/src/scitq2/param.py.
	type Param struct {
		Name     string      `json:"name"`
		Type     string      `json:"type"`
		Required bool        `json:"required"`
		Default  interface{} `json:"default"`
		Choices  interface{} `json:"choices"` // can be null or []string
		Help     string      `json:"help"`
		Requires interface{} `json:"requires"` // {other_param: expected_value, "when": optional_trigger} or null
	}

	var params []Param
	if err := json.Unmarshal([]byte(rawJSON), &params); err != nil {
		return "", fmt.Errorf("failed to parse param schema: %w", err)
	}

	// Collect available provider:region strings
	var providerRegions []string
	for _, p := range cfg.GetProviders() {
		for _, region := range p.GetRegions() {
			providerRegions = append(providerRegions, fmt.Sprintf("%s:%s", p.GetName(), region))
		}
	}

	// Apply transformation
	for i, p := range params {
		if strings.EqualFold(p.Type, "provider_region") {
			params[i].Type = "str"
			params[i].Choices = providerRegions
		}
	}

	transformed, err := json.MarshalIndent(params, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to encode transformed param schema: %w", err)
	}
	return string(transformed), nil
}

// RegisterAdhocRun creates a template_run row for a local Python DSL run —
// i.e. the client invoked `python my_script.py` directly, without uploading
// a template first. workflow_template_id stays NULL; script_name and
// script_sha256 record the identity of the launching script, and
// module_pins_json captures the Python-side versioning knobs (scitq2 version,
// etc.). The returned template_run_id is what the client passes to
// UpdateTemplateRun once it has created the workflow — same flow as the
// server-launched templates.
func (s *taskQueueServer) RegisterAdhocRun(ctx context.Context, req *pb.RegisterAdhocRunRequest) (*pb.TemplateRun, error) {
	if req.ScriptName == "" {
		return nil, fmt.Errorf("script_name is required")
	}
	if req.ScriptSha256 == "" {
		return nil, fmt.Errorf("script_sha256 is required")
	}
	paramValues := req.ParamValuesJson
	if paramValues == "" {
		paramValues = "{}"
	}

	user := GetUserFromContext(ctx)
	var userId *uint32
	if user != nil {
		uid := uint32(user.UserID)
		userId = &uid
	}

	var modulePinsJSON sql.NullString
	if req.ModulePinsJson != "" {
		modulePinsJSON = sql.NullString{String: req.ModulePinsJson, Valid: true}
	}

	var templateRunID int32
	var createdAt time.Time
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO template_run
		   (workflow_template_id, param_values, run_by, created_at,
		    script_name, script_sha256, module_pins)
		 VALUES (NULL, $1, $2, NOW(), $3, $4, $5)
		 RETURNING template_run_id, created_at`,
		paramValues, userId, req.ScriptName, req.ScriptSha256, modulePinsJSON,
	).Scan(&templateRunID, &createdAt)
	if err != nil {
		return nil, fmt.Errorf("failed to insert ad-hoc template_run: %w", err)
	}

	return &pb.TemplateRun{
		TemplateRunId:   templateRunID,
		Status:          "P",
		CreatedAt:       createdAt.Format(time.RFC3339),
		ParamValuesJson: paramValues,
	}, nil
}

// canonicalJSON normalizes a JSON object string (sorts keys, drops whitespace)
// so two param sets compare equal regardless of key order or formatting.
func canonicalJSON(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		s = "{}"
	}
	var v interface{}
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return "", err
	}
	b, err := json.Marshal(v) // encoding/json sorts map keys deterministically
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (s *taskQueueServer) RunTemplate(ctx context.Context, req *pb.RunTemplateRequest) (*pb.TemplateRun, error) {
	// Wait for Python DSL environment to be ready (bootstrapped async at startup)
	if s.pythonReady != nil {
		<-s.pythonReady
	}

	if req.WorkflowTemplateId == 0 {
		return nil, fmt.Errorf("workflow_template_id is required")
	}
	if req.ParamValuesJson == "" {
		return nil, fmt.Errorf("param_values_json is required")
	}

	var templateRunId int32
	var createdAt time.Time
	var workflowID sql.NullInt32
	user := GetUserFromContext(ctx)

	var userId *uint32
	if user != nil {
		uid := uint32(user.UserID)
		userId = &uid
	}

	// --continue: resolve the workflow to extend automatically — the caller's
	// most recent run of the same template NAME (any version) whose params
	// match. Fills extend_workflow_id, then falls through to the normal extend
	// path. Mutually exclusive with an explicit extend_workflow_id.
	if req.ContinueLast {
		if req.ExtendWorkflowId != nil {
			return nil, fmt.Errorf("continue_last and extend_workflow_id are mutually exclusive")
		}
		var tmplName string
		if e := s.db.QueryRowContext(ctx,
			`SELECT name FROM workflow_template WHERE workflow_template_id = $1`,
			req.WorkflowTemplateId).Scan(&tmplName); e != nil {
			return nil, fmt.Errorf("continue: template not found: %w", e)
		}
		wantParams, e := canonicalJSON(req.ParamValuesJson)
		if e != nil {
			return nil, fmt.Errorf("continue: invalid param_values_json: %w", e)
		}
		// Candidate prior runs: same template name (any version), same caller,
		// workflow still exists; newest first. Param match is done in Go on the
		// canonical form (SQL can't reliably canonicalize JSON).
		rows, e := s.db.QueryContext(ctx, `
			SELECT tr.workflow_id, tr.param_values, w.workflow_name, tr.created_at
			FROM template_run tr
			JOIN workflow_template wt ON wt.workflow_template_id = tr.workflow_template_id
			JOIN workflow w ON w.workflow_id = tr.workflow_id
			WHERE wt.name = $1
			  AND tr.run_by IS NOT DISTINCT FROM $2
			ORDER BY tr.created_at DESC
		`, tmplName, userId)
		if e != nil {
			return nil, fmt.Errorf("continue: failed to query prior runs: %w", e)
		}
		var resolvedID int32
		var resolvedName string
		var resolvedAt time.Time
		found := false
		for rows.Next() {
			var wid int32
			var pv sql.NullString
			var wn string
			var ca time.Time
			if rows.Scan(&wid, &pv, &wn, &ca) != nil {
				continue
			}
			cj, cerr := canonicalJSON(pv.String)
			if cerr != nil {
				continue
			}
			if cj == wantParams {
				resolvedID, resolvedName, resolvedAt, found = wid, wn, ca, true
				break
			}
		}
		rows.Close()
		if !found {
			return nil, fmt.Errorf("continue: no prior workflow found for template %q with these params — run without --continue to start a new workflow", tmplName)
		}
		log.Printf("↩︎ continue: extending workflow %d (%s, launched %s)", resolvedID, resolvedName, resolvedAt.Format(time.RFC3339))
		req.ExtendWorkflowId = &resolvedID
	}

	err := s.db.QueryRowContext(ctx,
		`INSERT INTO template_run (workflow_template_id, param_values, run_by, created_at)
		 VALUES ($1, $2, $3, NOW()) RETURNING template_run_id, created_at`,
		req.WorkflowTemplateId, req.ParamValuesJson, userId,
	).Scan(&templateRunId, &createdAt)
	if err != nil {
		return nil, fmt.Errorf("failed to insert template_run: %w", err)
	}

	// 🏃 Actually run the script
	authToken := extractTokenFromContext(ctx)
	timeout := time.Duration(s.cfg.Scitq.GRPCDSLTimeout) * time.Second
	// Detach the subprocess from the client's RPC context — a client that gives
	// up waiting (e.g. MCP 60s timeout on a large template materialising thousands
	// of tasks) would otherwise kill the script mid-submission and leave a half-
	// built workflow in DB. Parent to the server's shutdown context instead, so
	// the only things that cancel the subprocess are real server shutdown or the
	// configured GRPCDSLTimeout.
	runCtx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	// Detect script type from stored path
	var scriptPath string
	err = s.db.QueryRowContext(ctx,
		`SELECT script_path FROM workflow_template WHERE workflow_template_id = $1`,
		req.WorkflowTemplateId,
	).Scan(&scriptPath)
	if err != nil {
		return nil, fmt.Errorf("template not found: %w", err)
	}
	runMode := "run"
	if strings.HasSuffix(scriptPath, ".yaml") || strings.HasSuffix(scriptPath, ".yml") {
		runMode = "yaml_run"
	}
	if req.NoRecruiters {
		runMode += "_no_recruiters"
	}
	stdout, stderr, exitCode, runErr := s.scriptRunner(
		runCtx,
		scriptPath,
		runMode,
		req.ParamValuesJson,
		templateRunId,
		authToken,
		req.GetExtendWorkflowId(),
		req.RetryFailedOnly,
	)

	// Use a non-canceled context for the finalize/cleanup DB writes. If we fail
	// because the client disconnected, `ctx` is already Done — using it would
	// silently no-op the cleanup and leave orphaned partial state behind.
	finalizeCtx, finalizeCancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer finalizeCancel()

	if runErr != nil || exitCode != 0 {
		errMsg := fmt.Sprintf("script failed (exit=%d): \n %s \n %s", exitCode, stdout, stderr)
		log.Printf("⚠️ RunTemplate script error: %s", errMsg)

		_, _ = s.db.ExecContext(finalizeCtx, `
			UPDATE template_run SET error_message = $1, status = 'F' WHERE template_run_id = $2
		`, errMsg, templateRunId)
		// Only auto-delete the workflow attached to this template_run if
		// the DSL created it fresh for this run. In extend mode
		// (--extend-workflow / --continue) the workflow row already
		// existed and the DSL is operating on it in-place — deleting it
		// on a mid-script crash wipes ALL its succeeded tasks and any
		// pre-existing history. 2026-07-08 incident: an
		// EditAndRetryTask race on workflow 3331 (SCAPIS) exited the DSL
		// non-zero and this DELETE removed the whole workflow. The extend
		// path leaves stale template_run state behind; that's fine —
		// an orphan template_run with status=F is diagnostic noise, not
		// data loss.
		if req.GetExtendWorkflowId() == 0 && req.GetContinueLast() == false {
			s.deleteTemplateRunWorkflow(finalizeCtx, templateRunId)
		} else {
			log.Printf("↩︎ extend mode: preserving workflow attached to template_run %d despite script failure", templateRunId)
		}

		return &pb.TemplateRun{
			TemplateRunId:      templateRunId,
			WorkflowTemplateId: req.WorkflowTemplateId,
			CreatedAt:          createdAt.Format(time.RFC3339),
			ParamValuesJson:    req.ParamValuesJson,
			ErrorMessage:       proto.String(errMsg),
			Status:             "F",
		}, nil
	} else {
		var err error
		_, err = s.db.ExecContext(finalizeCtx, `
			UPDATE template_run SET status = 'S' WHERE template_run_id = $1
		`, templateRunId)
		if err != nil {
			log.Printf("⚠️ failed to update template_run status: %v", err)
		}
		err = s.db.QueryRowContext(finalizeCtx, `
			SELECT workflow_id FROM template_run WHERE template_run_id = $1
		`, templateRunId).Scan(&workflowID)

		if err != nil {
			msg := fmt.Sprintf("⚠️ failed to load workflow_id for template_run: %v", err)
			log.Println(msg)
			_, _ = s.db.ExecContext(finalizeCtx, `
				UPDATE template_run SET status = 'F', error_message = $1 WHERE template_run_id = $2
			`, msg, templateRunId)

			return &pb.TemplateRun{
				TemplateRunId:      templateRunId,
				WorkflowTemplateId: req.WorkflowTemplateId,
				CreatedAt:          createdAt.Format(time.RFC3339),
				ParamValuesJson:    req.ParamValuesJson,
				Status:             "F",
				ErrorMessage:       proto.String(msg),
			}, nil
		}

		if !workflowID.Valid {
			msg := "⚠️ workflow_id is NULL — cannot activate tasks"
			log.Println(msg)
			_, _ = s.db.ExecContext(finalizeCtx, `
						UPDATE template_run SET status = 'F', error_message = $1 WHERE template_run_id = $2
					`, msg, templateRunId)

			return &pb.TemplateRun{
				TemplateRunId:      templateRunId,
				WorkflowTemplateId: req.WorkflowTemplateId,
				CreatedAt:          createdAt.Format(time.RFC3339),
				ParamValuesJson:    req.ParamValuesJson,
				Status:             "F",
				ErrorMessage:       proto.String(msg),
			}, nil
		}

		_, err = s.db.ExecContext(finalizeCtx, `
			UPDATE workflow SET status = 'R' WHERE workflow_id = $1
		`, workflowID.Int32)
		if err != nil {
			msg := fmt.Sprintf("⚠️ failed to update workflow status: %v", err)
			log.Println(msg)
			_, _ = s.db.ExecContext(finalizeCtx, `
				UPDATE template_run SET status = 'F', error_message = $1 WHERE template_run_id = $2
			`, msg, templateRunId)
			return &pb.TemplateRun{
				TemplateRunId:      templateRunId,
				WorkflowTemplateId: req.WorkflowTemplateId,
				CreatedAt:          createdAt.Format(time.RFC3339),
				ParamValuesJson:    req.ParamValuesJson,
				Status:             "F",
				ErrorMessage:       proto.String(msg),
			}, nil
		}
		ws.EmitWS("workflow", workflowID.Int32, "status", struct {
			WorkflowId int32  `json:"workflowId"`
			Status     string `json:"status"`
		}{
			WorkflowId: workflowID.Int32,
			Status:     "R",
		})
		s.triggerAssign()
	}

	log.Printf("✅ RunTemplate script completed successfully: %s", stdout)
	if stderr != "" {
		log.Printf("⚠️ Warning: %s", stderr)
	}

	// ✅ Script ran successfully.
	resp := &pb.TemplateRun{
		TemplateRunId:      templateRunId,
		WorkflowTemplateId: req.WorkflowTemplateId,
		CreatedAt:          createdAt.Format(time.RFC3339),
		ParamValuesJson:    req.ParamValuesJson,
		Status:             "S",
		WorkflowId:         proto.Int32(workflowID.Int32),
	}
	// Only surface stderr when there's actual content — otherwise the CLI
	// prints an empty "Warning:" line on every successful run.
	if strings.TrimSpace(stderr) != "" {
		resp.ErrorMessage = proto.String(stderr)
	}
	details := requestDetails(req)
	details["template_run_id"] = templateRunId
	s.audit(ctx, "workflow.run_template", "workflow", workflowID.Int32, details)
	return resp, nil
}

type ParamSpec struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	// Default and Choices accept whatever JSON type the schema carries —
	// boolean, integer, float, string, etc. The Python side
	// (ParamSpec.schema in python/src/scitq2/param.py) emits native
	// types, not stringified defaults, so a YAML `default: true` round-
	// trips as the JSON literal `true`. Trying to unmarshal that into
	// `string` aborted the whole UploadTemplate with "json: cannot
	// unmarshal bool into Go struct field". Neither field is consumed
	// downstream (UploadTemplate only validates Name/Type and then
	// stores the schema verbatim), so the loose `interface{}` typing
	// has no downside.
	Default interface{}   `json:"default"`
	Help    string        `json:"help"` // Or `json:"description"` if your field is named so
	Choices []interface{} `json:"choices,omitempty"`
}

// extractYAMLMetadata parses a YAML template and returns JSON metadata
// (name, version, description) without executing any code.
//
// Handles all three common `description:` shapes:
//
//	description: single-line value
//	description: "quoted value"
//	description: >             # folded block — newlines become spaces
//	  first line
//	  second line
//	description: |             # literal block — newlines preserved
//	  line one
//	  line two
func extractYAMLMetadata(content []byte) (string, error) {
	meta := map[string]string{}
	lines := strings.Split(string(content), "\n")

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		// Top-level fields start at column 0 (no indentation, not a comment,
		// not a list item).
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' || line[0] == '#' || line[0] == '-' {
			continue
		}
		for _, key := range []string{"name", "version", "description"} {
			if !strings.HasPrefix(line, key+":") {
				continue
			}
			val := strings.TrimSpace(strings.TrimPrefix(line, key+":"))

			// Block scalar indicators — consume indented continuation lines
			// until we hit a top-level line or EOF. `>` folds newlines to
			// spaces (except blank lines → newline), `|` keeps newlines.
			if val == ">" || val == "|" || strings.HasPrefix(val, ">-") || strings.HasPrefix(val, "|-") {
				folded := val == ">" || strings.HasPrefix(val, ">-")
				var parts []string
				for j := i + 1; j < len(lines); j++ {
					next := lines[j]
					if len(next) == 0 {
						// Blank line: in folded mode emits a hard newline,
						// in literal mode emits an empty line.
						parts = append(parts, "")
						continue
					}
					if next[0] != ' ' && next[0] != '\t' {
						// Hit a top-level key — block ended.
						break
					}
					parts = append(parts, strings.TrimSpace(next))
				}
				var body string
				if folded {
					// Fold: join non-empty runs with single spaces, preserve
					// blank-line boundaries as newlines.
					var sb strings.Builder
					prevBlank := false
					for idx, p := range parts {
						if p == "" {
							if !prevBlank && sb.Len() > 0 {
								sb.WriteByte('\n')
							}
							prevBlank = true
							continue
						}
						if sb.Len() > 0 && !prevBlank {
							sb.WriteByte(' ')
						}
						sb.WriteString(p)
						prevBlank = false
						_ = idx
					}
					body = sb.String()
				} else {
					body = strings.Join(parts, "\n")
				}
				meta[key] = strings.TrimSpace(body)
				break
			}

			// Regular single-line value.
			meta[key] = strings.Trim(val, `"'`)
			break
		}
	}

	if meta["name"] == "" {
		return "", fmt.Errorf("YAML template missing 'name' field")
	}
	if meta["version"] == "" {
		meta["version"] = "0.0.0"
	}
	jsonBytes, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	return string(jsonBytes), nil
}

func (s *taskQueueServer) UploadTemplate(ctx context.Context, req *pb.UploadTemplateRequest) (*pb.UploadTemplateResponse, error) {
	// Detect file type from filename
	isYAML := false
	if req.Filename != nil {
		ext := strings.ToLower(filepath.Ext(*req.Filename))
		isYAML = ext == ".yaml" || ext == ".yml"
	}

	// 1️⃣ Write script to temp file
	pattern := "scitq_template_*.py"
	if isYAML {
		pattern = "scitq_template_*.yaml"
	}
	tempScript, err := os.CreateTemp("", pattern)
	if err != nil {
		return nil, fmt.Errorf("failed to create temp script file: %w", err)
	}
	defer os.Remove(tempScript.Name())

	if _, err := tempScript.Write(req.Script); err != nil {
		return nil, fmt.Errorf("failed to write script content: %w", err)
	}
	tempScript.Close()

	// 2️⃣ Extract metadata
	var stdoutMeta, stderrMeta string
	var exitCodeMeta int
	authToken := extractTokenFromContext(ctx)

	if isYAML {
		// YAML: extract metadata directly from the file content
		meta, err := extractYAMLMetadata(req.Script)
		if err != nil {
			return &pb.UploadTemplateResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to parse YAML metadata: %v", err),
			}, nil
		}
		stdoutMeta = meta
	} else {
		// Python: run with --metadata
		stdoutMeta, stderrMeta, exitCodeMeta, err = s.scriptRunner(
			ctx,
			tempScript.Name(),
			"metadata",
			"",
			0,
			authToken,
			0,     // extendWorkflowID: metadata/params don't extend
			false, // retryFailedOnly
		)
	}
	if err != nil || exitCodeMeta != 0 {
		return &pb.UploadTemplateResponse{
			Success: false,
			Message: fmt.Sprintf("script metadata execution failed: %v\n%s", err, stderrMeta),
		}, nil
	}

	// 3️⃣ Parse metadata JSON
	var meta struct {
		Name        string `json:"name"`
		Version     string `json:"version"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal([]byte(stdoutMeta), &meta); err != nil {
		return &pb.UploadTemplateResponse{
			Success: false,
			Message: fmt.Sprintf("invalid JSON output from --metadata: %v\n%s", err, stderrMeta),
		}, nil
	}

	if meta.Name == "" || meta.Version == "" {
		return &pb.UploadTemplateResponse{
			Success: false,
			Message: fmt.Sprintf("metadata must include 'name' and 'version'\n%s", stderrMeta),
		}, nil
	}

	// 4️⃣ Check if name/version exists
	var existingID int32
	err = s.db.QueryRowContext(ctx,
		`SELECT workflow_template_id FROM workflow_template WHERE name = $1 AND version = $2`,
		meta.Name, meta.Version,
	).Scan(&existingID)

	if err == nil && !req.Force {
		return &pb.UploadTemplateResponse{
			Success: false,
			Message: fmt.Sprintf("template %q version %q already exists\n%s", meta.Name, meta.Version, stderrMeta),
		}, nil
	}
	if err != sql.ErrNoRows && err != nil {
		return nil, fmt.Errorf("failed to check existing template: %w", err)
	}

	// 4️⃣.b Resolve the folder for this upload. Rule:
	//  - If the caller passed req.Folder, normalize + validate it.
	//  - Else look up the folder of the most recent existing version with
	//    the same name (preserves the invariant "all versions of a name
	//    share one folder").
	//  - Else root ("").
	// We compute folder before the INSERT so the new row goes to the right
	// place in one shot.
	var folder string
	if req.Folder != nil {
		normalized, nerr := normalizeFolderPath(*req.Folder)
		if nerr != nil {
			return &pb.UploadTemplateResponse{
				Success: false,
				Message: fmt.Sprintf("invalid folder: %v", nerr),
			}, nil
		}
		folder = normalized
	} else {
		var existingFolder sql.NullString
		err := s.db.QueryRowContext(ctx,
			`SELECT folder FROM workflow_template WHERE name = $1 ORDER BY uploaded_at DESC LIMIT 1`,
			meta.Name,
		).Scan(&existingFolder)
		if err != nil && err != sql.ErrNoRows {
			return nil, fmt.Errorf("failed to look up existing folder for %q: %w", meta.Name, err)
		}
		if existingFolder.Valid {
			folder = existingFolder.String
		}
	}

	// 5️⃣ Extract params
	var stdoutParams, stderrParams string
	if isYAML {
		// YAML: use yaml_runner --params
		stdoutParams, stderrParams, exitCodeMeta, err = s.scriptRunner(
			ctx,
			tempScript.Name(),
			"yaml_params",
			"",
			0,
			authToken,
			0,     // extendWorkflowID: metadata/params don't extend
			false, // retryFailedOnly
		)
	} else {
		stdoutParams, stderrParams, _, err = s.scriptRunner(
			ctx,
			tempScript.Name(),
			"params",
			"",
			0,
			authToken,
			0,     // extendWorkflowID: metadata/params don't extend
			false, // retryFailedOnly
		)
	}
	if err != nil {
		return &pb.UploadTemplateResponse{
			Success: false,
			Message: fmt.Sprintf("params extraction failed: %v\n%s", err, stderrParams),
		}, nil
	}

	var paramList []ParamSpec
	if err := json.Unmarshal([]byte(stdoutParams), &paramList); err != nil {
		// Note: this used to log stdoutMeta/stderrMeta (the metadata-phase
		// output, which is always either valid JSON or the YAML-metadata
		// scanner's output), hiding what actually went wrong with --params.
		// Log the params-phase stdout/stderr so failures are diagnosable.
		return &pb.UploadTemplateResponse{
			Success: false,
			Message: fmt.Sprintf("invalid JSON output from --params: %v\nstdout=%q\nstderr=%q", err, stdoutParams, stderrParams),
		}, nil
	}

	paramMap := make(map[string]ParamSpec)
	for _, p := range paramList {
		if p.Name == "" {
			return &pb.UploadTemplateResponse{
				Success: false,
				Message: fmt.Sprintf("invalid param: missing 'name'\n%s", stderrMeta),
			}, nil
		}
		paramMap[p.Name] = p
	}

	// Strict validation
	for name, param := range paramMap {
		if param.Type == "" {
			return &pb.UploadTemplateResponse{
				Success: false,
				Message: fmt.Sprintf("invalid param %q: missing 'type'\n%s", name, stderrMeta),
			}, nil
		}

		// Allowed param types. Keep in sync with the type names emitted
		// by python/src/scitq2/param.py — primitives (str/int/float/bool)
		// plus the marker types whose `__type_name__` is exposed in the
		// schema: provider_region, path, text.
		switch param.Type {
		case "str", "int", "float", "bool", "provider_region", "path", "text":
			// OK
		default:
			return &pb.UploadTemplateResponse{
				Success: false,
				Message: fmt.Sprintf("param %q has unknown type %q\n%s", name, param.Type, stderrMeta),
			}, nil
		}

	}

	success := true
	if stderrMeta != "" || stderrParams != "" {
		if !req.Force {
			success = false
		}
		log.Printf("📎 Template upload warnings:\n%s\n%s", stderrMeta, stderrParams)
	}

	if !success {
		return &pb.UploadTemplateResponse{
			Success: success,
			Message: strings.TrimSpace(stderrMeta + "\n" + stderrParams),
		}, fmt.Errorf("📎 Template upload warnings and no force:\n%s\n%s", stderrMeta, stderrParams)
	} else {
		// 6️⃣ Insert or replace into workflow_template
		var templateID int32
		if req.Force && existingID != 0 {
			_, err := s.db.ExecContext(ctx,
				`UPDATE workflow_template
			 SET description = $1, script_path = $2, params_schema = $3, folder = $4, uploaded_at = NOW()
			 WHERE workflow_template_id = $5`,
				meta.Description, "", stdoutParams, folder, existingID,
			)
			if err != nil {
				return nil, fmt.Errorf("failed to update existing template: %w", err)
			}
			templateID = existingID
		} else {
			err = s.db.QueryRowContext(ctx,
				`INSERT INTO workflow_template (name, version, description, script_path, params_schema, folder, uploaded_at)
			 VALUES ($1, $2, $3, '', $4, $5, NOW())
			 RETURNING workflow_template_id`,
				meta.Name, meta.Version, meta.Description, stdoutParams, folder,
			).Scan(&templateID)
			if err != nil {
				return nil, fmt.Errorf("failed to insert new template: %w", err)
			}
		}

		// 6️⃣.b Enforce the per-name folder invariant when the caller moved
		// this template via req.Folder. Earlier versions of the same name
		// now get the same folder in one UPDATE. (No-op when the folder is
		// unchanged or no prior versions exist.)
		if req.Folder != nil {
			if _, err := s.db.ExecContext(ctx,
				`UPDATE workflow_template SET folder = $1 WHERE name = $2 AND folder <> $1`,
				folder, meta.Name,
			); err != nil {
				return nil, fmt.Errorf("failed to propagate folder to other versions: %w", err)
			}
		}

		// 7️⃣ Move file to final location
		ext := ".py"
		if isYAML {
			ext = ".yaml"
		}
		finalPath := filepath.Join(s.cfg.Scitq.ScriptRoot, fmt.Sprintf("%d%s", templateID, ext))
		if err := os.MkdirAll(s.cfg.Scitq.ScriptRoot, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create script_root dir: %w", err)
		}
		if err := os.Rename(tempScript.Name(), finalPath); err != nil {
			return nil, fmt.Errorf("failed to move script to final location: %w", err)
		}

		// 8️⃣ Update script_path
		_, err = s.db.ExecContext(ctx,
			`UPDATE workflow_template SET script_path = $1 WHERE workflow_template_id = $2`,
			finalPath, templateID,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to update script path: %w", err)
		}

		processedParams, err := transformParamSchema(stdoutParams, s.cfg)
		if err != nil {
			return nil, fmt.Errorf("failed to transform params: %w", err)
		}

		ws.EmitWS("template", templateID, "uploaded", struct {
			WorkflowTemplateId int32  `json:"workflowTemplateId"`
			Name               string `json:"name"`
			Version            string `json:"version"`
			Description        string `json:"description"`
			ParamJson          string `json:"paramJson"`
			UploadedAt         string `json:"uploadedAt"`
		}{
			WorkflowTemplateId: templateID,
			Name:               meta.Name,
			Version:            meta.Version,
			Description:        meta.Description,
			ParamJson:          processedParams,
			UploadedAt:         time.Now().Format(time.RFC3339),
		})

		s.audit(ctx, "template.upload", "template", templateID, map[string]any{
			"name": meta.Name, "version": meta.Version, "folder": folder, "force": req.Force,
		})
		return &pb.UploadTemplateResponse{
			Success:            success,
			Message:            strings.TrimSpace(stderrMeta + "\n" + stderrParams),
			WorkflowTemplateId: &templateID,
			Name:               &meta.Name,
			Version:            &meta.Version,
			Description:        &meta.Description,
			ParamJson:          &processedParams,
			Folder:             &folder,
		}, nil
	}

}

func (s *taskQueueServer) ListTemplates(ctx context.Context, req *pb.TemplateFilter) (*pb.TemplateList, error) {
	var args []any
	var clauses []string

	query := `
		SELECT workflow_template_id, name, version, description, params_schema, uploaded_at, uploaded_by, hidden, folder
		FROM workflow_template
	`

	// Handle exact ID
	if req.WorkflowTemplateId != nil {
		clauses = append(clauses, "workflow_template_id = $1")
		args = append(args, *req.WorkflowTemplateId)
	} else {
		if req.Name != nil {
			clauses = append(clauses, fmt.Sprintf("name LIKE $%d::TEXT", len(args)+1))
			args = append(args, *req.Name)
		}
		// `latest` is treated as "no version filter"; the actual collapse
		// to one row per name happens below in code (see latest-collapse).
		if req.Version != nil && *req.Version != "latest" {
			clauses = append(clauses, fmt.Sprintf("version LIKE $%d::TEXT", len(args)+1))
			args = append(args, *req.Version)
		}
	}

	// Hidden filter: by default exclude hidden templates from results so
	// they don't clutter `scitq template list` and the UI. Set show_hidden
	// to include them; useful for archival, audit, or un-hiding.
	showHidden := req.ShowHidden != nil && *req.ShowHidden
	if !showHidden {
		clauses = append(clauses, "hidden = FALSE")
	}

	// Folder prefix filter: `folder = $p` matches the folder itself,
	// `folder LIKE $p || '/%'` matches everything nested under it. Pass
	// an empty string (or omit) to see every folder. Trailing slash is
	// tolerated so `--folder foo/` works the same as `--folder foo`.
	if req.Folder != nil {
		prefix := strings.TrimRight(*req.Folder, "/")
		if prefix == "" {
			// explicit "root only" when the caller passed "" or "/"
			clauses = append(clauses, "folder = ''")
		} else {
			clauses = append(clauses, fmt.Sprintf("(folder = $%d OR folder LIKE $%d::TEXT || '/%%')", len(args)+1, len(args)+1))
			args = append(args, prefix)
		}
	}

	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}

	query += " ORDER BY uploaded_at DESC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query templates: %w", err)
	}
	defer rows.Close()

	var templates []*pb.Template
	for rows.Next() {
		var t pb.Template
		var uploadedBy sql.NullInt32
		var uploadedAt time.Time
		var rawParams sql.NullString

		if err := rows.Scan(&t.WorkflowTemplateId, &t.Name, &t.Version, &t.Description, &rawParams, &uploadedAt, &uploadedBy, &t.Hidden, &t.Folder); err != nil {
			return nil, fmt.Errorf("failed to scan template: %w", err)
		}

		t.UploadedAt = uploadedAt.Format(time.RFC3339)
		if uploadedBy.Valid {
			t.UploadedBy = proto.Int32(uploadedBy.Int32)
		}
		if rawParams.Valid {
			t.ParamJson, err = transformParamSchema(rawParams.String, s.cfg)
			if err != nil {
				return nil, fmt.Errorf("template %s (id: %d) params could not be transformed %s -> %v",
					t.Name, t.WorkflowTemplateId, rawParams.String, err)
			}
		}
		templates = append(templates, &t)
	}

	// Latest-only collapse: by default keep one row per name (the most
	// recently uploaded), so `scitq template list` shows what's currently
	// available to run without history clutter. Skipped when:
	//   - all_versions=true (operator wants full history)
	//   - workflow_template_id was specified (single-row query)
	//   - version is set to a specific value other than "latest"
	collapseToLatest := true
	if req.AllVersions != nil && *req.AllVersions {
		collapseToLatest = false
	}
	if req.WorkflowTemplateId != nil {
		collapseToLatest = false
	}
	if req.Version != nil && *req.Version != "" && *req.Version != "latest" {
		collapseToLatest = false
	}
	if collapseToLatest {
		// Count versions per name *before* collapsing so the UI can decide
		// whether a per-template "more versions" dropdown is worth showing.
		// Counts honour the same hidden filter the listing uses (templates
		// slice was already filtered by hidden = FALSE in SQL when
		// show_hidden was off, so the count is the visible-version count).
		counts := make(map[string]int32, len(templates))
		for _, t := range templates {
			counts[t.Name]++
		}
		latest := make(map[string]*pb.Template) // name → latest version
		for _, t := range templates {
			if existing, ok := latest[t.Name]; !ok || t.UploadedAt > existing.UploadedAt {
				latest[t.Name] = t
			}
		}
		var latestList []*pb.Template
		for name, t := range latest {
			t.VersionCount = counts[name]
			latestList = append(latestList, t)
		}
		templates = latestList
	}

	// Sort templates alphabetically by name (case-insensitive) so listings
	// are predictable and easy to scan in CLI and UI. In all-versions mode
	// rows with the same name are tied; sub-order them by uploaded_at desc
	// so the newest version of each name still bubbles up first.
	sort.SliceStable(templates, func(i, j int) bool {
		ni := strings.ToLower(templates[i].Name)
		nj := strings.ToLower(templates[j].Name)
		if ni != nj {
			return ni < nj
		}
		return templates[i].UploadedAt > templates[j].UploadedAt
	})

	return &pb.TemplateList{Templates: templates}, nil
}

// UpdateTemplate edits in-place fields on a workflow_template row.
// `hidden` toggles visibility; `folder` moves the template (and every
// other version sharing its name) to a new folder path. Uploads still
// go through UploadTemplate which validates and bumps the version.
func (s *taskQueueServer) UpdateTemplate(ctx context.Context, req *pb.UpdateTemplateRequest) (*pb.Template, error) {
	if req.WorkflowTemplateId == 0 {
		return nil, fmt.Errorf("workflow_template_id is required")
	}
	if req.Hidden == nil && req.Folder == nil {
		return nil, fmt.Errorf("no fields to update (set hidden and/or folder)")
	}

	if req.Hidden != nil {
		res, err := s.db.ExecContext(ctx,
			`UPDATE workflow_template SET hidden = $1 WHERE workflow_template_id = $2`,
			*req.Hidden, req.WorkflowTemplateId)
		if err != nil {
			return nil, fmt.Errorf("failed to update template %d: %w", req.WorkflowTemplateId, err)
		}
		if rows, _ := res.RowsAffected(); rows == 0 {
			return nil, fmt.Errorf("template %d not found", req.WorkflowTemplateId)
		}
		if *req.Hidden {
			log.Printf("🙈 Template %d hidden", req.WorkflowTemplateId)
		} else {
			log.Printf("👁️ Template %d unhidden", req.WorkflowTemplateId)
		}
	}

	if req.Folder != nil {
		normalized, nerr := normalizeFolderPath(*req.Folder)
		if nerr != nil {
			return nil, fmt.Errorf("invalid folder: %w", nerr)
		}
		// Look up the template name so we can propagate the folder change
		// to every version sharing it in one statement. We fetch the name
		// to make the UPDATE scoped and to produce a clearer "not found"
		// error than silently updating zero rows.
		var name string
		if err := s.db.QueryRowContext(ctx,
			`SELECT name FROM workflow_template WHERE workflow_template_id = $1`,
			req.WorkflowTemplateId,
		).Scan(&name); err != nil {
			if err == sql.ErrNoRows {
				return nil, fmt.Errorf("template %d not found", req.WorkflowTemplateId)
			}
			return nil, fmt.Errorf("failed to read template name: %w", err)
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE workflow_template SET folder = $1 WHERE name = $2`,
			normalized, name,
		); err != nil {
			return nil, fmt.Errorf("failed to move template %q to folder %q: %w", name, normalized, err)
		}
		log.Printf("📁 Template %q moved to folder %q (all versions)", name, normalized)
	}

	s.audit(ctx, "template.update", "template", req.WorkflowTemplateId, requestDetails(req))

	// Echo back the updated row so the caller sees the new state.
	list, err := s.ListTemplates(ctx, &pb.TemplateFilter{
		WorkflowTemplateId: &req.WorkflowTemplateId,
		ShowHidden:         proto.Bool(true), // include even if just hidden
	})
	if err != nil || list == nil || len(list.Templates) == 0 {
		return nil, fmt.Errorf("template %d updated but failed to read back", req.WorkflowTemplateId)
	}
	return list.Templates[0], nil
}

func (s *taskQueueServer) ListTemplateRuns(ctx context.Context, req *pb.TemplateRunFilter) (*pb.TemplateRunList, error) {
	// LEFT JOIN on workflow_template so ad-hoc runs (workflow_template_id
	// IS NULL) still show up — their identity is carried by script_name /
	// script_sha256 instead of template name/version.
	query := `
		SELECT
			r.template_run_id,
			r.workflow_template_id,
			t.name AS template_name,
			t.version AS template_version,
			w.workflow_name,
			r.run_by,
			u.username,
			r.status,
			r.workflow_id,
			r.created_at,
			r.param_values,
			r.error_message,
			r.script_name,
			r.script_sha256
		FROM template_run r
		LEFT JOIN workflow_template t ON r.workflow_template_id = t.workflow_template_id
		LEFT JOIN workflow w ON r.workflow_id = w.workflow_id
		LEFT JOIN scitq_user u ON r.run_by = u.user_id
	`
	args := []interface{}{}
	conds := []string{}
	if req.WorkflowTemplateId != nil {
		conds = append(conds, fmt.Sprintf("r.workflow_template_id = $%d", len(args)+1))
		args = append(args, *req.WorkflowTemplateId)
	}
	if req.TemplateRunId != nil {
		conds = append(conds, fmt.Sprintf("r.template_run_id = $%d", len(args)+1))
		args = append(args, *req.TemplateRunId)
	}
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY created_at DESC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query template runs: %w", err)
	}
	defer rows.Close()

	var runs []*pb.TemplateRun

	for rows.Next() {
		var r pb.TemplateRun
		var workflowTemplateID sql.NullInt32
		var workflowID sql.NullInt32
		var errorMsg sql.NullString
		var scriptName, scriptSha sql.NullString
		var createdAt time.Time

		if err := rows.Scan(&r.TemplateRunId, &workflowTemplateID, &r.TemplateName, &r.TemplateVersion,
			&r.WorkflowName, &r.RunBy, &r.RunByUsername, &r.Status, &workflowID, &createdAt,
			&r.ParamValuesJson, &errorMsg, &scriptName, &scriptSha); err != nil {
			return nil, fmt.Errorf("failed to scan template run: %w", err)
		}

		if workflowTemplateID.Valid {
			r.WorkflowTemplateId = workflowTemplateID.Int32
		}
		r.CreatedAt = createdAt.Format(time.RFC3339)
		if workflowID.Valid {
			r.WorkflowId = proto.Int32(workflowID.Int32)
		}
		if errorMsg.Valid {
			r.ErrorMessage = proto.String(errorMsg.String)
		}
		if scriptName.Valid {
			r.ScriptName = proto.String(scriptName.String)
		}
		if scriptSha.Valid {
			r.ScriptSha256 = proto.String(scriptSha.String)
		}
		runs = append(runs, &r)
	}

	return &pb.TemplateRunList{Runs: runs}, nil
}

func (s *taskQueueServer) DeleteTemplateRun(ctx context.Context, req *pb.DeleteTemplateRunRequest) (*pb.Ack, error) {
	if req.GetTemplateRunId() == 0 {
		return &pb.Ack{Success: false}, fmt.Errorf("template_run_id is required")
	}

	const query = `DELETE FROM template_run WHERE template_run_id = $1`

	result, err := s.db.ExecContext(ctx, query, req.TemplateRunId)
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("failed to delete template_run: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return &pb.Ack{Success: false}, fmt.Errorf("could not determine if delete succeeded: %w", err)
	}
	if rows == 0 {
		return &pb.Ack{Success: false}, fmt.Errorf("template_run %d not found", req.TemplateRunId)
	}

	return &pb.Ack{Success: true}, nil
}

// DownloadTemplate returns the script content of a template.
func (s *taskQueueServer) DownloadTemplate(ctx context.Context, req *pb.DownloadTemplateRequest) (*pb.FileContent, error) {
	var scriptPath string

	if req.WorkflowTemplateId != nil && *req.WorkflowTemplateId != 0 {
		err := s.db.QueryRowContext(ctx,
			`SELECT script_path FROM workflow_template WHERE workflow_template_id = $1`,
			*req.WorkflowTemplateId).Scan(&scriptPath)
		if err != nil {
			return nil, fmt.Errorf("template not found: %w", err)
		}
	} else if req.Name != nil {
		query := `SELECT script_path FROM workflow_template WHERE name = $1`
		args := []any{*req.Name}
		if req.Version != nil && *req.Version != "latest" {
			query += ` AND version = $2`
			args = append(args, *req.Version)
		} else {
			query += ` ORDER BY uploaded_at DESC LIMIT 1`
		}
		err := s.db.QueryRowContext(ctx, query, args...).Scan(&scriptPath)
		if err != nil {
			return nil, fmt.Errorf("template not found: %w", err)
		}
	} else {
		return nil, fmt.Errorf("either workflow_template_id or name is required")
	}

	content, err := os.ReadFile(scriptPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read template file: %w", err)
	}
	return &pb.FileContent{
		Filename: filepath.Base(scriptPath),
		Content:  content,
	}, nil
}

// ---------------------------------------------------------------------------
// Module library (versioned YAML modules store — see specs/module_library.md)
// ---------------------------------------------------------------------------

// UpgradeBundledModules seeds/updates the `module` table from the bundled
// YAML modules shipped with the installed scitq2_modules Python package.
// See specs/module_library.md for rules. This is the server-side backend
// of `scitq module upgrade`.
//
// The server does not walk the Python site-packages directly; instead, it
// invokes `python -m scitq2.yaml_runner --list-bundled` inside the
// configured venv, which prints one JSON object per bundled module:
//
//	{"path", "version", "description", "content_sha256", "content_base64"}
//
// The server then matches each entry against the `module` table and applies
// seeding logic, returning a human report plus summary counters. Dry-run
// by default; `apply=true` commits the writes.
func (s *taskQueueServer) UpgradeBundledModules(ctx context.Context, req *pb.UpgradeBundledModulesRequest) (*pb.UpgradeBundledModulesResponse, error) {
	if u := GetUserFromContext(ctx); u == nil || !u.IsAdmin {
		return nil, fmt.Errorf("admin privileges required to upgrade bundled modules")
	}

	venvPython := filepath.Join(s.cfg.Scitq.ScriptVenv, "bin", "python")
	cmd := exec.CommandContext(ctx, venvPython, "-m", "scitq2.yaml_runner", "--list-bundled")
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to enumerate bundled modules: %w", err)
	}

	type bundledEntry struct {
		Path          string `json:"path"`
		Version       any    `json:"version"`
		Description   any    `json:"description"`
		ContentSha256 string `json:"content_sha256"`
		ContentBase64 string `json:"content_base64"`
	}

	var reportLines []string
	var inserted, forksPreserved, conflicts, skipped, upToDate int32

	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e bundledEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			reportLines = append(reportLines, fmt.Sprintf("? (unparseable line) parse-error  %v", err))
			continue
		}
		versionStr, _ := e.Version.(string)
		descStr, _ := e.Description.(string)
		if versionStr == "" {
			skipped++
			reportLines = append(reportLines, fmt.Sprintf("%-40s (no version)         skipped  add `version: \"x.y.z\"` to the YAML to seed", e.Path))
			continue
		}
		if versionStr == "latest" {
			skipped++
			reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s skipped  reserved version alias", e.Path, versionStr))
			continue
		}

		content, err := base64.StdEncoding.DecodeString(e.ContentBase64)
		if err != nil {
			reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s error    %v", e.Path, versionStr, err))
			continue
		}

		var existingOrigin sql.NullString
		var existingSha sql.NullString
		err = s.db.QueryRowContext(ctx,
			`SELECT origin, content_sha FROM module WHERE path=$1 AND version=$2`,
			e.Path, versionStr).Scan(&existingOrigin, &existingSha)
		if err == sql.ErrNoRows {
			if req.Apply {
				// Write the file first, then index.
				if err := writeModuleFile(s.cfg.Scitq.ModulesRoot, e.Path, versionStr, content); err != nil {
					reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s error    disk write: %v", e.Path, versionStr, err))
					continue
				}
				_, err = s.db.ExecContext(ctx, `
					INSERT INTO module (path, version, content_sha, origin, bundled_sha, description)
					VALUES ($1, $2, $3, 'B', $3, $4)
				`, e.Path, versionStr, e.ContentSha256, descStr)
				if err != nil {
					reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s error    %v", e.Path, versionStr, err))
					continue
				}
			}
			inserted++
			reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s bundled  new", e.Path, versionStr))
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to check module %s@%s: %w", e.Path, versionStr, err)
		}

		switch existingOrigin.String {
		case "F":
			forksPreserved++
			reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s forked   keep (local edits detected)", e.Path, versionStr))
		case "B":
			if existingSha.String == e.ContentSha256 {
				upToDate++
				reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s bundled  up-to-date", e.Path, versionStr))
			} else {
				conflicts++
				reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s CONFLICT same (path,version) re-shipped with different bytes (packaging bug? not overwritten)", e.Path, versionStr))
			}
		case "L":
			conflicts++
			reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s CONFLICT local upload collides with a bundled version number (not overwritten)", e.Path, versionStr))
		default:
			reportLines = append(reportLines, fmt.Sprintf("%-40s %-20s ?        unexpected origin=%s", e.Path, versionStr, existingOrigin.String))
		}
	}

	// Footer
	footer := fmt.Sprintf("\n%d inserted, %d forks preserved, %d conflicts, %d skipped, %d up-to-date.",
		inserted, forksPreserved, conflicts, skipped, upToDate)
	if !req.Apply {
		footer += "\n(dry-run — re-run with --apply to write)"
	}

	return &pb.UpgradeBundledModulesResponse{
		Report:         strings.Join(reportLines, "\n") + footer,
		Inserted:       inserted,
		ForksPreserved: forksPreserved,
		Conflicts:      conflicts,
		Skipped:        skipped,
		UpToDate:       upToDate,
	}, nil
}

// matchExcludeGlob returns true if `path` matches `pattern` under the
// autoupgrade_exclude grammar:
//   - exact match (no wildcards)
//   - single-segment `*` via filepath.Match (e.g. `metagenomics/*` matches
//     `metagenomics/foo` but not `metagenomics/foo/bar`)
//   - recursive `/**` tail (e.g. `internal/**` matches `internal/x` and
//     `internal/x/y`; and matches the bare `internal` too for completeness)
func matchExcludeGlob(pattern, path string) bool {
	if pattern == path {
		return true
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		return path == prefix || strings.HasPrefix(path, prefix+"/")
	}
	matched, err := filepath.Match(pattern, path)
	if err != nil {
		return false
	}
	return matched
}

// autoUpgradeBundledModules seeds/updates bundled modules at server startup
// from the installed scitq2_modules Python package. Opt-out via
// `scitq.autoupgrade_modules: false`; selective opt-out via the
// `autoupgrade_exclude` glob list. Applies the same upsert rules as the
// admin-invoked UpgradeBundledModules RPC (skip forks, skip SHA-matching
// bundled, refuse SHA-mismatch same-version without --force). Never
// deletes rows. Logs a single-line summary so quiet restarts stay quiet.
func (s *taskQueueServer) autoUpgradeBundledModules(ctx context.Context) {
	if !s.cfg.Scitq.AutoupgradeModules {
		return
	}
	venvPython := filepath.Join(s.cfg.Scitq.ScriptVenv, "bin", "python")
	cmd := exec.CommandContext(ctx, venvPython, "-m", "scitq2.yaml_runner", "--list-bundled")
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	out, err := cmd.Output()
	if err != nil {
		log.Printf("⚠️ auto-upgrade modules: failed to enumerate bundled modules: %v", err)
		return
	}

	type bundledEntry struct {
		Path          string `json:"path"`
		Version       any    `json:"version"`
		Description   any    `json:"description"`
		ContentSha256 string `json:"content_sha256"`
		ContentBase64 string `json:"content_base64"`
	}

	var inserted, matched, excluded, forksPreserved, conflicts, skipped int
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e bundledEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}

		// Apply exclusion patterns.
		isExcluded := false
		for _, pat := range s.cfg.Scitq.AutoupgradeExclude {
			if matchExcludeGlob(pat, e.Path) {
				isExcluded = true
				break
			}
		}
		if isExcluded {
			excluded++
			continue
		}

		versionStr, _ := e.Version.(string)
		descStr, _ := e.Description.(string)
		if versionStr == "" || versionStr == "latest" {
			skipped++
			continue
		}
		content, err := base64.StdEncoding.DecodeString(e.ContentBase64)
		if err != nil {
			skipped++
			continue
		}

		var existingOrigin sql.NullString
		var existingSha sql.NullString
		err = s.db.QueryRowContext(ctx,
			`SELECT origin, content_sha FROM module WHERE path=$1 AND version=$2`,
			e.Path, versionStr).Scan(&existingOrigin, &existingSha)
		if err == sql.ErrNoRows {
			if err := writeModuleFile(s.cfg.Scitq.ModulesRoot, e.Path, versionStr, content); err != nil {
				log.Printf("⚠️ auto-upgrade modules: write %s@%s failed: %v", e.Path, versionStr, err)
				conflicts++
				continue
			}
			_, insErr := s.db.ExecContext(ctx, `
				INSERT INTO module (path, version, content_sha, origin, bundled_sha, description)
				VALUES ($1, $2, $3, 'B', $3, $4)
			`, e.Path, versionStr, e.ContentSha256, descStr)
			if insErr != nil {
				log.Printf("⚠️ auto-upgrade modules: insert %s@%s failed: %v", e.Path, versionStr, insErr)
				conflicts++
				continue
			}
			inserted++
			continue
		}
		if err != nil {
			log.Printf("⚠️ auto-upgrade modules: lookup %s@%s failed: %v", e.Path, versionStr, err)
			conflicts++
			continue
		}
		switch existingOrigin.String {
		case "F":
			forksPreserved++
		case "B":
			if existingSha.String == e.ContentSha256 {
				matched++
			} else {
				log.Printf("⚠️ auto-upgrade modules: same (path,version) re-shipped with different bytes at %s@%s — not overwritten (run `scitq module upgrade --force` to resolve)", e.Path, versionStr)
				conflicts++
			}
		case "L":
			// Two sub-cases:
			//   sha matches → operator re-uploaded a byte-identical copy
			//     of the bundled module. Silently flip origin back to 'B'
			//     so we don't repeat this check forever and the upgrade
			//     path stays unblocked.
			//   sha differs → real local divergence. Record the bundled
			//     sha on the row (so `scitq module conflicts` is a pure
			//     DB query, no Python subprocess) and warn.
			if existingSha.String == e.ContentSha256 {
				if _, uErr := s.db.ExecContext(ctx,
					`UPDATE module SET origin='B', bundled_sha=$1 WHERE path=$2 AND version=$3`,
					e.ContentSha256, e.Path, versionStr); uErr != nil {
					log.Printf("⚠️ auto-upgrade modules: failed to auto-promote identical L→B for %s@%s: %v", e.Path, versionStr, uErr)
					conflicts++
				} else {
					log.Printf("📦 auto-upgrade modules: promoted identical local copy %s@%s back to bundled", e.Path, versionStr)
					matched++
				}
			} else {
				if _, uErr := s.db.ExecContext(ctx,
					`UPDATE module SET bundled_sha=$1 WHERE path=$2 AND version=$3 AND (bundled_sha IS DISTINCT FROM $1)`,
					e.ContentSha256, e.Path, versionStr); uErr != nil {
					log.Printf("⚠️ auto-upgrade modules: failed to record bundled_sha on L row %s@%s: %v", e.Path, versionStr, uErr)
				}
				log.Printf("⚠️ auto-upgrade modules: local upload diverges from bundled %s@%s — not overwritten (use `scitq module delete %s@%s` then restart to revert to bundled)", e.Path, versionStr, e.Path, versionStr)
				conflicts++
			}
		}
	}

	if inserted+forksPreserved+conflicts > 0 || excluded > 0 {
		// Something interesting happened — summary is worth logging.
		log.Printf("📦 auto-upgrade: inserted %d, matched %d, excluded %d, forks preserved %d, conflicts %d, skipped %d",
			inserted, matched, excluded, forksPreserved, conflicts, skipped)
	}
	// Pure no-op (matched only) → silent; nothing new to say.
}

// GetModuleOrigin returns provenance metadata for a single module row.
// Accepts `path` with an optional `version`; empty version resolves to
// the highest-ordered row at that path.
func (s *taskQueueServer) GetModuleOrigin(ctx context.Context, req *pb.ModuleOriginRequest) (*pb.ModuleOriginResponse, error) {
	path, err := normalizeModulePath(req.Path)
	if err != nil {
		return nil, err
	}

	var (
		version, originCode, contentSha string
		bundledSha, description         sql.NullString
		uploadedAt                      time.Time
		uploadedBy                      sql.NullInt32
	)
	if req.Version == "" || req.Version == "latest" {
		err = s.db.QueryRowContext(ctx, `
			SELECT version, origin, content_sha, bundled_sha, description, uploaded_at, uploaded_by
			  FROM module
			 WHERE path = $1
			 ORDER BY version DESC
			 LIMIT 1
		`, path).Scan(&version, &originCode, &contentSha, &bundledSha, &description, &uploadedAt, &uploadedBy)
	} else {
		version = req.Version
		err = s.db.QueryRowContext(ctx, `
			SELECT origin, content_sha, bundled_sha, description, uploaded_at, uploaded_by
			  FROM module
			 WHERE path = $1 AND version = $2
		`, path, req.Version).Scan(&originCode, &contentSha, &bundledSha, &description, &uploadedAt, &uploadedBy)
	}
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("module %q not found", req.Path)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to fetch module origin: %w", err)
	}

	// Resolve uploaded_by → username (best-effort; empty on failure).
	var username string
	if uploadedBy.Valid {
		_ = s.db.QueryRowContext(ctx, `SELECT username FROM scitq_user WHERE user_id = $1`, uploadedBy.Int32).Scan(&username)
	}

	// "fork is outdated" heuristic: a forked row whose path has a newer
	// bundled row with different bundled_sha256 from ours is a candidate
	// for review.
	forkOutdated := false
	if originCode == "F" && bundledSha.Valid {
		var latestBundledSha sql.NullString
		_ = s.db.QueryRowContext(ctx, `
			SELECT content_sha FROM module
			 WHERE path = $1 AND origin = 'B' AND version > $2
			 ORDER BY version DESC LIMIT 1
		`, path, version).Scan(&latestBundledSha)
		if latestBundledSha.Valid && latestBundledSha.String != bundledSha.String {
			forkOutdated = true
		}
	}

	originLabel := map[string]string{"B": "bundled", "L": "local", "F": "forked"}[originCode]

	return &pb.ModuleOriginResponse{
		Path:            path,
		Version:         version,
		Origin:          originLabel,
		ContentSha256:   contentSha,
		BundledSha256:   bundledSha.String,
		Description:     description.String,
		UploadedAt:      uploadedAt.UTC().Format(time.RFC3339),
		UploadedBy:      username,
		ForkIsOutdated:  forkOutdated,
	}, nil
}

// ForkModule clones a source module row to a new (path, new_version) row
// with origin='F'. Typical flow: admin forks a bundled module so they can
// `download` + edit + `upload --force` with a site-specific change, keeping
// the bundled row intact for future `module upgrade` reconciliation.
func (s *taskQueueServer) ForkModule(ctx context.Context, req *pb.ForkModuleRequest) (*pb.Ack, error) {
	if u := GetUserFromContext(ctx); u == nil || !u.IsAdmin {
		return nil, fmt.Errorf("admin privileges required to fork a module")
	}
	path, err := normalizeModulePath(req.SourcePath)
	if err != nil {
		return nil, err
	}
	if req.NewVersion == "" {
		return nil, fmt.Errorf("new_version is required")
	}
	if req.NewVersion == "latest" {
		return nil, fmt.Errorf("'latest' is a reserved version alias")
	}

	// Load source metadata (content comes from disk).
	var srcVersion, srcContentSha string
	var srcDescription sql.NullString
	if req.SourceVersion == "" || req.SourceVersion == "latest" {
		err = s.db.QueryRowContext(ctx, `
			SELECT version, content_sha, description FROM module
			 WHERE path = $1 ORDER BY version DESC LIMIT 1
		`, path).Scan(&srcVersion, &srcContentSha, &srcDescription)
	} else {
		srcVersion = req.SourceVersion
		err = s.db.QueryRowContext(ctx, `
			SELECT content_sha, description FROM module
			 WHERE path = $1 AND version = $2
		`, path, req.SourceVersion).Scan(&srcContentSha, &srcDescription)
	}
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("source module %s@%s not found", path, req.SourceVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load source module: %w", err)
	}
	srcContent, err := readModuleFile(s.cfg.Scitq.ModulesRoot, path, srcVersion)
	if err != nil {
		return nil, fmt.Errorf("source module %s@%s metadata exists but file missing: %w", path, srcVersion, err)
	}

	var uploadedBy *uint32
	if u := GetUserFromContext(ctx); u != nil {
		uid := uint32(u.UserID)
		uploadedBy = &uid
	}

	// Copy content to the new version's on-disk location, then insert the
	// fork metadata row.
	if err := writeModuleFile(s.cfg.Scitq.ModulesRoot, path, req.NewVersion, srcContent); err != nil {
		return nil, fmt.Errorf("failed to write fork %s@%s to disk: %w", path, req.NewVersion, err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO module (path, version, content_sha, origin, bundled_sha, description, uploaded_by)
		VALUES ($1, $2, $3, 'F', $3, $4, $5)
	`, path, req.NewVersion, srcContentSha, srcDescription, uploadedBy)
	if err != nil {
		// Most likely: unique violation on (path, new_version) — surface cleanly.
		return nil, fmt.Errorf("failed to create fork %s@%s: %w", path, req.NewVersion, err)
	}
	log.Printf("📦 Module forked: %s@%s → %s@%s (origin=F)", path, srcVersion, path, req.NewVersion)
	return &pb.Ack{Success: true}, nil
}

// DeleteModule drops a (path, version) module row from the DB and removes
// the on-disk content. After deletion, the next auto-upgrade pass (or
// server restart) reinserts the bundled copy if one exists at the same
// (path, version) — that's the canonical way to revert a local fork or
// upload back to the shipped version.
func (s *taskQueueServer) DeleteModule(ctx context.Context, req *pb.DeleteModuleRequest) (*pb.Ack, error) {
	if u := GetUserFromContext(ctx); u == nil || !u.IsAdmin {
		return nil, fmt.Errorf("admin privileges required to delete a module")
	}
	path, err := normalizeModulePath(req.Path)
	if err != nil {
		return nil, err
	}
	if req.Version == "" {
		return nil, fmt.Errorf("version is required (refusing to delete every version at path %q)", path)
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM module WHERE path=$1 AND version=$2`,
		path, req.Version)
	if err != nil {
		return nil, fmt.Errorf("failed to delete module %q@%q: %w", path, req.Version, err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		return nil, fmt.Errorf("module %q@%q not found", path, req.Version)
	}
	// Best-effort: remove the on-disk file. A missing file is fine (the
	// row was authoritative anyway). Any other error is logged but does
	// not roll back the DB delete — the row is the source of truth.
	if err := os.Remove(moduleFilePath(s.cfg.Scitq.ModulesRoot, path, req.Version)); err != nil && !os.IsNotExist(err) {
		log.Printf("⚠️ Module deleted from DB but on-disk file lingered for %s@%s: %v", path, req.Version, err)
	}
	log.Printf("📦 Module deleted: %s@%s", path, req.Version)
	return &pb.Ack{Success: true}, nil
}

// importLegacyOnDiskModules migrates pre-library private modules living as
// flat files in `{script_root}/modules/*.yaml` into the `module` table. Runs
// once at server startup; any module already present in the DB is left
// alone, so repeated invocations are idempotent and safe to leave wired
// after migration is complete.
//
// Legacy modules had no version field; we import them as `0.0.0` so they
// stay addressable. Subsequent uploads should bump to a real version.
func (s *taskQueueServer) importLegacyOnDiskModules() {
	modulesDir := filepath.Join(s.cfg.Scitq.ScriptRoot, "modules")
	entries, err := os.ReadDir(modulesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		log.Printf("⚠️ module migration: cannot read %s: %v", modulesDir, err)
		return
	}
	imported := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		path, err := normalizeModulePath(name)
		if err != nil {
			log.Printf("⚠️ module migration: skipping %q (%v)", name, err)
			continue
		}

		fullPath := filepath.Join(modulesDir, name)
		content, err := os.ReadFile(fullPath)
		if err != nil {
			log.Printf("⚠️ module migration: cannot read %s: %v", fullPath, err)
			continue
		}
		version := extractModuleVersion(content)
		if version == "" {
			version = "0.0.0"
		}
		if version == "latest" {
			log.Printf("⚠️ module migration: skipping %q (has reserved version 'latest')", name)
			continue
		}

		// Skip if already present (idempotent).
		var exists int
		err = s.db.QueryRow(`SELECT 1 FROM module WHERE path=$1 AND version=$2`, path, version).Scan(&exists)
		if err == nil {
			continue
		}
		if err != sql.ErrNoRows {
			log.Printf("⚠️ module migration: check failed for %s@%s: %v", path, version, err)
			continue
		}

		sha := sha256.Sum256(content)
		shaHex := hex.EncodeToString(sha[:])
		description := extractModuleDescription(content)
		// Write the content to the canonical on-disk location first — the
		// filesystem is the source of truth and must always be consistent
		// with the metadata row.
		if err := writeModuleFile(s.cfg.Scitq.ModulesRoot, path, version, content); err != nil {
			log.Printf("⚠️ module migration: write %s@%s failed: %v", path, version, err)
			continue
		}
		if _, err := s.db.Exec(`
			INSERT INTO module (path, version, content_sha, origin, description)
			VALUES ($1, $2, $3, 'L', $4)
		`, path, version, shaHex, description); err != nil {
			log.Printf("⚠️ module migration: insert failed for %s@%s: %v", path, version, err)
			continue
		}
		imported++
	}
	if imported > 0 {
		log.Printf("📦 Migrated %d legacy on-disk module(s) into the module library", imported)
	}
}

// migrateModuleContentToDisk is the one-shot startup hook that dumps any
// legacy DB-embedded content to the canonical on-disk location and
// clears the column. Idempotent: on later restarts, the SELECT returns
// zero rows and the function no-ops. Runs AFTER the migrations-up have
// executed (so `content` is nullable), but BEFORE anything reads modules.
func (s *taskQueueServer) migrateModuleContentToDisk(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT module_id, path, version, content FROM module WHERE content IS NOT NULL`)
	if err != nil {
		log.Printf("⚠️ module content migration: query failed: %v", err)
		return
	}
	defer rows.Close()

	type pending struct {
		id      int64
		path    string
		version string
		content []byte
	}
	var items []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.path, &p.version, &p.content); err != nil {
			log.Printf("⚠️ module content migration: scan failed: %v", err)
			continue
		}
		items = append(items, p)
	}
	rows.Close()

	if len(items) == 0 {
		return
	}

	var dumped, failed int
	for _, p := range items {
		if err := writeModuleFile(s.cfg.Scitq.ModulesRoot, p.path, p.version, p.content); err != nil {
			log.Printf("⚠️ module content migration: write %s@%s failed: %v", p.path, p.version, err)
			failed++
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE module SET content = NULL WHERE module_id = $1`, p.id); err != nil {
			log.Printf("⚠️ module content migration: clear content for %s@%s failed: %v", p.path, p.version, err)
			failed++
			continue
		}
		dumped++
	}
	log.Printf("📦 module content migration: dumped %d rows to %s (%d failed)",
		dumped, s.cfg.Scitq.ModulesRoot, failed)
}

// reindexModulesDirectory walks the modules tree and inserts metadata
// rows for any files not already tracked in the `module` table. Lets
// the DB recover from a full drop by rebuilding from the filesystem
// (which is authoritative). Origin is guessed from the top-level
// namespace: `genomics/*` and `metagenomics/*` → B, everything else →
// L. Admins can correct with `scitq module set-origin` later.
func (s *taskQueueServer) reindexModulesDirectory(ctx context.Context) {
	root := s.cfg.Scitq.ModulesRoot
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			if err := os.MkdirAll(root, 0o755); err != nil {
				log.Printf("⚠️ module reindex: cannot create %s: %v", root, err)
			}
			return
		}
		log.Printf("⚠️ module reindex: cannot stat %s: %v", root, err)
		return
	}

	var reindexed int
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // skip inaccessible entries, keep walking
		}
		if info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(p, ".yaml") && !strings.HasSuffix(p, ".yml") {
			return nil
		}
		// Layout: <root>/<path>/<version>.yaml  →  relpath = <path>/<version>.yaml
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		dir, file := filepath.Split(rel)
		dir = strings.TrimSuffix(dir, "/")
		if dir == "" {
			return nil // module without a version subdir — not our layout
		}
		version := strings.TrimSuffix(strings.TrimSuffix(file, ".yaml"), ".yml")
		modulePath := dir

		var existing int
		qErr := s.db.QueryRowContext(ctx,
			`SELECT 1 FROM module WHERE path=$1 AND version=$2`, modulePath, version).Scan(&existing)
		if qErr == nil {
			return nil // already indexed
		}
		if qErr != sql.ErrNoRows {
			log.Printf("⚠️ module reindex: lookup %s@%s failed: %v", modulePath, version, qErr)
			return nil
		}

		content, readErr := os.ReadFile(p)
		if readErr != nil {
			log.Printf("⚠️ module reindex: read %s failed: %v", p, readErr)
			return nil
		}
		sum := sha256.Sum256(content)
		sha := hex.EncodeToString(sum[:])
		origin := "L"
		if strings.HasPrefix(modulePath, "genomics/") || strings.HasPrefix(modulePath, "metagenomics/") {
			origin = "B"
		}
		description := extractModuleDescription(content)
		if _, insErr := s.db.ExecContext(ctx, `
			INSERT INTO module (path, version, content_sha, origin, description)
			VALUES ($1, $2, $3, $4, $5)
		`, modulePath, version, sha, origin, description); insErr != nil {
			log.Printf("⚠️ module reindex: insert %s@%s failed: %v", modulePath, version, insErr)
			return nil
		}
		reindexed++
		return nil
	})
	if err != nil {
		log.Printf("⚠️ module reindex: walk %s failed: %v", root, err)
	}
	if reindexed > 0 {
		log.Printf("📦 module reindex: recovered %d metadata row(s) from %s", reindexed, root)
	}
}


// moduleFilePath returns the canonical on-disk location of a module's
// content under modulesRoot. The tree is organised as
// `<modulesRoot>/<path>/<version>.yaml`, preserving the namespace
// structure so admins can `cd` / `grep` / git-track the directory.
func moduleFilePath(modulesRoot, path, version string) string {
	return filepath.Join(modulesRoot, filepath.FromSlash(path), version+".yaml")
}

// writeModuleFile creates any missing parent directories and writes the
// module content to the canonical location. Content is written to a
// temp file and renamed to provide atomicity against crashes mid-write.
func writeModuleFile(modulesRoot, path, version string, content []byte) error {
	dest := moduleFilePath(modulesRoot, path, version)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("module dir create: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".modupload-*.tmp")
	if err != nil {
		return fmt.Errorf("module tempfile: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("module write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("module close: %w", err)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("module rename: %w", err)
	}
	return nil
}

// readModuleFile loads module content from the canonical location.
// Missing files become a well-typed error so callers can degrade
// gracefully (e.g. surface a "module row exists but file missing —
// reindex needed" diagnostic).
func readModuleFile(modulesRoot, path, version string) ([]byte, error) {
	return os.ReadFile(moduleFilePath(modulesRoot, path, version))
}

// normalizeModulePath validates and canonicalises the namespace path of a
// module. The on-the-wire `filename` field may be `my_aligner`,
// `my_aligner.yaml`, `genetic/my_aligner`, or `genetic/my_aligner.yaml`. We
// strip the extension and reject traversal / absolute paths / empty segments.
func normalizeModulePath(filename string) (string, error) {
	if filename == "" {
		return "", fmt.Errorf("filename is required")
	}
	name := filename
	for _, ext := range []string{".yaml", ".yml"} {
		if strings.HasSuffix(name, ext) {
			name = strings.TrimSuffix(name, ext)
			break
		}
	}
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("module path must be relative (got %q)", filename)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid module path %q", filename)
		}
	}
	return name, nil
}

// parseModulePathVersion parses a reference of the form `path` or
// `path@version`. An empty version string means "latest".
func parseModulePathVersion(ref string) (string, string, error) {
	path := ref
	version := ""
	if idx := strings.LastIndex(ref, "@"); idx >= 0 {
		path = ref[:idx]
		version = ref[idx+1:]
	}
	norm, err := normalizeModulePath(path)
	if err != nil {
		return "", "", err
	}
	return norm, version, nil
}

// extractModuleVersion pulls the `version:` field from the YAML content.
// Keeps this deliberately simple (regex on the top-level key) instead of
// hauling in a YAML parser — modules with an inline `version:` inside a
// nested block would be unusual and can be addressed later.
func extractModuleVersion(content []byte) string {
	for _, line := range strings.Split(string(content), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "version:") {
			v := strings.TrimSpace(strings.TrimPrefix(trimmed, "version:"))
			v = strings.Trim(v, `"'`)
			return v
		}
	}
	return ""
}

// extractModuleDescription does the same for `description:` (best-effort,
// single-line only; multi-line descriptions just yield "").
func extractModuleDescription(content []byte) string {
	for _, line := range strings.Split(string(content), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "description:") {
			v := strings.TrimSpace(strings.TrimPrefix(trimmed, "description:"))
			v = strings.Trim(v, `"'`)
			if strings.HasPrefix(v, "|") || strings.HasPrefix(v, ">") {
				return "" // block scalar — skip for now
			}
			return v
		}
	}
	return ""
}

// UploadModule stores a YAML module in the DB-backed module library.
//
// Backward-compat notes:
//   - `filename` now accepts slashes (e.g. `genetic/fastp` or
//     `genetic/fastp.yaml`). Flat names (the pre-library behaviour) keep
//     working unchanged.
//   - The YAML content MUST include a top-level `version:` field. Legacy
//     uploads without it are rejected with a clear error — the caller can
//     add `version: "0.0.1"` to their YAML and retry.
//   - `force=true` overwrites an existing (path, version) row in place;
//     `force=false` rejects duplicates. This mirrors the old "refuse
//     without --force" semantic, now scoped to (path, version).
func (s *taskQueueServer) UploadModule(ctx context.Context, req *pb.UploadModuleRequest) (*pb.Ack, error) {
	path, err := normalizeModulePath(req.Filename)
	if err != nil {
		return nil, err
	}
	if len(req.Content) == 0 {
		return nil, fmt.Errorf("module content is empty")
	}
	version := extractModuleVersion(req.Content)
	if version == "" {
		return nil, fmt.Errorf("module %q has no top-level 'version:' field — required by the module library", path)
	}
	if version == "latest" {
		return nil, fmt.Errorf("'latest' is a reserved version alias; use a concrete version string")
	}

	sha := sha256.Sum256(req.Content)
	shaHex := hex.EncodeToString(sha[:])
	description := extractModuleDescription(req.Content)

	var uploadedBy *uint32
	if u := GetUserFromContext(ctx); u != nil {
		uid := uint32(u.UserID)
		uploadedBy = &uid
	}

	// Existing row?
	var existingOrigin sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT origin FROM module WHERE path = $1 AND version = $2`,
		path, version).Scan(&existingOrigin)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("failed to check existing module: %w", err)
	}
	if err == nil {
		if !req.Force {
			return nil, fmt.Errorf("module %q version %q already exists (use --force to overwrite)", path, version)
		}
		// Overwriting: preserve 'B' as 'F' to reflect local edit of a bundled row.
		newOrigin := existingOrigin.String
		if newOrigin == "B" {
			newOrigin = "F"
		} else if newOrigin == "" {
			newOrigin = "L"
		}
		// Write the file first. If the DB update fails afterward, the
		// file-on-disk is still the latest content — subsequent reindex
		// will re-match. This is strictly safer than writing the DB first.
		if err := writeModuleFile(s.cfg.Scitq.ModulesRoot, path, version, req.Content); err != nil {
			return nil, fmt.Errorf("failed to write module %q@%q to disk: %w", path, version, err)
		}
		_, err = s.db.ExecContext(ctx, `
			UPDATE module
			   SET content_sha=$1, origin=$2, uploaded_at=NOW(),
			       uploaded_by=$3, description=$4
			 WHERE path=$5 AND version=$6
		`, shaHex, newOrigin, uploadedBy, description, path, version)
		if err != nil {
			return nil, fmt.Errorf("failed to update module %q@%q: %w", path, version, err)
		}
		log.Printf("📦 Module updated: %s@%s (%d bytes, origin=%s)", path, version, len(req.Content), newOrigin)
		return &pb.Ack{Success: true}, nil
	}

	if err := writeModuleFile(s.cfg.Scitq.ModulesRoot, path, version, req.Content); err != nil {
		return nil, fmt.Errorf("failed to write module %q@%q to disk: %w", path, version, err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO module (path, version, content_sha, origin, uploaded_by, description)
		VALUES ($1, $2, $3, 'L', $4, $5)
	`, path, version, shaHex, uploadedBy, description)
	if err != nil {
		return nil, fmt.Errorf("failed to insert module %q@%q: %w", path, version, err)
	}
	log.Printf("📦 Module uploaded: %s@%s (%d bytes, origin=L)", path, version, len(req.Content))
	return &pb.Ack{Success: true}, nil
}

// ListModules returns every (path, version) row. Populates both the legacy
// flat `modules` string list and the structured `entries`. Old clients
// reading only `modules` keep working unchanged.
func (s *taskQueueServer) ListModules(ctx context.Context, _ *emptypb.Empty) (*pb.ModuleList, error) {
	return s.listModulesCore(ctx, "", false, "", false)
}

// ListModulesFiltered is the v2 surface taking an optional path filter and
// a latest-only flag. Backs `scitq module list --versions X` and `--latest`.
func (s *taskQueueServer) ListModulesFiltered(ctx context.Context, req *pb.ModuleListFilter) (*pb.ModuleList, error) {
	pathFilter := ""
	if req.Path != nil {
		p, err := normalizeModulePath(*req.Path)
		if err != nil {
			return nil, err
		}
		pathFilter = p
	}
	latestOnly := false
	if req.LatestOnly != nil {
		latestOnly = *req.LatestOnly
	}
	originFilter := ""
	if req.Origin != nil && *req.Origin != "" {
		// Accept either the single-letter on-disk form (B/L/F, case-
		// insensitive) or the spelled-out public form (bundled/local/
		// forked). Anything else is an unrecognised origin and we surface
		// the valid options rather than silently returning zero rows.
		switch strings.ToLower(*req.Origin) {
		case "b", "bundled":
			originFilter = "B"
		case "l", "local":
			originFilter = "L"
		case "f", "forked":
			originFilter = "F"
		default:
			return nil, fmt.Errorf("unknown origin %q: expected one of bundled, local, forked (or B/L/F)", *req.Origin)
		}
	}
	conflictsOnly := req.ConflictsOnly != nil && *req.ConflictsOnly
	return s.listModulesCore(ctx, pathFilter, latestOnly, originFilter, conflictsOnly)
}

func (s *taskQueueServer) listModulesCore(ctx context.Context, pathFilter string, latestOnly bool, originFilter string, conflictsOnly bool) (*pb.ModuleList, error) {
	query := `
		SELECT path, version, origin, COALESCE(description, '')
		  FROM module
	`
	args := []any{}
	where := []string{}
	if pathFilter != "" {
		args = append(args, pathFilter)
		where = append(where, fmt.Sprintf("path = $%d", len(args)))
	}
	if originFilter != "" {
		args = append(args, originFilter)
		where = append(where, fmt.Sprintf("origin = $%d", len(args)))
	}
	if conflictsOnly {
		// L row whose bundled_sha has been populated by auto-upgrade —
		// i.e. an L upload still in place at a path/version that also
		// has a bundled entry whose bytes differ. Identical-byte L copies
		// get auto-promoted to 'B' on server start, so they're not here.
		where = append(where, "origin = 'L'", "bundled_sha IS NOT NULL")
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY path, version"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list modules: %w", err)
	}
	defer rows.Close()

	originLabel := map[string]string{"B": "bundled", "L": "local", "F": "forked"}
	var entries []*pb.ModuleEntry
	var names []string
	for rows.Next() {
		var path, version, origin, description string
		if err := rows.Scan(&path, &version, &origin, &description); err != nil {
			return nil, fmt.Errorf("failed to scan module row: %w", err)
		}
		entries = append(entries, &pb.ModuleEntry{
			Path:        path,
			Version:     version,
			Origin:      originLabel[origin],
			Description: description,
		})
		names = append(names, path+"@"+version)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// latest_only: keep only the highest-ordered version per path (rows are
	// already sorted ascending, so the last occurrence of each path wins).
	if latestOnly {
		keep := make(map[string]int)
		for i, e := range entries {
			keep[e.Path] = i
		}
		newEntries := make([]*pb.ModuleEntry, 0, len(keep))
		newNames := make([]string, 0, len(keep))
		for i, e := range entries {
			if keep[e.Path] == i {
				newEntries = append(newEntries, e)
				newNames = append(newNames, names[i])
			}
		}
		entries = newEntries
		names = newNames
	}

	return &pb.ModuleList{Modules: names, Entries: entries}, nil
}

// DownloadModule fetches module bytes from the library. Accepts:
//   - `genomics/fastp@1.2.0` — path + exact version
//   - `genomics/fastp@latest` or `genomics/fastp` — highest version
//   - bare `fastp` — legacy flat path, highest version
//
// The DB row is the index; content is read from the canonical on-disk
// location `<ModulesRoot>/<path>/<version>.yaml`.
func (s *taskQueueServer) DownloadModule(ctx context.Context, req *pb.DownloadModuleRequest) (*pb.FileContent, error) {
	path, version, err := parseModulePathVersion(req.Filename)
	if err != nil {
		return nil, err
	}

	var resolvedVersion string
	if version == "" || version == "latest" {
		err = s.db.QueryRowContext(ctx, `
			SELECT version FROM module
			 WHERE path = $1
			 ORDER BY version DESC
			 LIMIT 1
		`, path).Scan(&resolvedVersion)
	} else {
		err = s.db.QueryRowContext(ctx, `
			SELECT version FROM module
			 WHERE path = $1 AND version = $2
		`, path, version).Scan(&resolvedVersion)
	}
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("module %q not found", req.Filename)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load module %q: %w", req.Filename, err)
	}
	content, err := readModuleFile(s.cfg.Scitq.ModulesRoot, path, resolvedVersion)
	if err != nil {
		return nil, fmt.Errorf("module %q metadata row exists but file is missing or unreadable (%v). Run a server restart to reindex, or re-upload.", req.Filename, err)
	}
	return &pb.FileContent{
		Filename: path + "@" + resolvedVersion,
		Content:  content,
	}, nil
}

// deleteTemplateRunWorkflow deletes the workflow a failed template run
// created, with its tasks and their log files. Best effort: the run is
// already reported failed.
func (s *taskQueueServer) deleteTemplateRunWorkflow(ctx context.Context, templateRunID int32) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("⚠️ could not delete workflow of failed template run %d: %v", templateRunID, err)
		return
	}
	defer tx.Rollback()
	const wf = `(SELECT workflow_id FROM template_run WHERE template_run_id = $1)`
	taskIDs, err := deleteStepTasks(ctx, tx, "workflow_id = "+wf, templateRunID)
	if err == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM workflow WHERE workflow_id = `+wf, templateRunID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("⚠️ could not delete workflow of failed template run %d: %v", templateRunID, err)
		return
	}
	s.removeTaskLogs(taskIDs)
}
