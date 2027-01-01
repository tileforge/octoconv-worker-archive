package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tileforge/octoconv/workertelemetry"

	"github.com/tileforge/octoconv-worker-archive/internal/zippack"
)

const (
	envProtocolCoreURL  = "ARCHIVE_PROTOCOL_CORE_URL"
	envProtocolCert     = "ARCHIVE_PROTOCOL_CLIENT_CERT"
	envProtocolKey      = "ARCHIVE_PROTOCOL_CLIENT_KEY"
	envProtocolCA       = "ARCHIVE_PROTOCOL_CLIENT_CA"
	envProtocolWorkerID = "ARCHIVE_PROTOCOL_WORKER_ID"
	envProtocolManifest = "ARCHIVE_PROTOCOL_MANIFEST_PATH"

	maxProtocolFileBytes int64 = 100 << 20
	maxProtocolJSONBytes int64 = 262144
	maxArchiveMembers          = 32

	zipLocalHeaderLen    = 30
	zipDataDescriptorLen = 16
	zipCentralHeaderLen  = 46
	zipEndRecordLen      = 22
	archiveInputCeiling  = 100 << 20
	archiveOutputSlack   = 1 << 20
	archiveScratchBudget = archiveInputCeiling + archiveInputCeiling + archiveOutputSlack

	stoppedNotifyTimeout  = 5 * time.Second
	terminalReportTimeout = 5 * time.Second
	helloTimeout          = 10 * time.Second
	pullGrace             = 5 * time.Second

	protocolVersion = 2
	zipContentType  = "application/zip"
)

var (
	errOriginRejected    = errors.New("origin_rejected")
	errSessionClosed     = errors.New("session_closed")
	errAttemptNotActive  = errors.New("attempt_not_active")
	errSessionTerminated = errors.New("terminate")
	errScratchBudget     = errors.New("scratch budget")
	errInputSize         = errors.New("input size")
	errOutputTooLarge    = errors.New("output too large")
)

func archiveEngineCode(err error) string {
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "engine_error"
}

// protocolSuiteOK accepts the three TLS 1.3 suites Worker Protocol v2 allows.
func protocolSuiteOK(state tls.ConnectionState) error {
	if state.Version != tls.VersionTLS13 {
		return errors.New("tls version")
	}
	switch state.CipherSuite {
	case tls.TLS_AES_128_GCM_SHA256, tls.TLS_AES_256_GCM_SHA384, tls.TLS_CHACHA20_POLY1305_SHA256:
		return nil
	default:
		return errors.New("tls suite")
	}
}

type protocolDial struct {
	ready        bool
	core         *url.URL
	certFile     string
	keyFile      string
	caFile       string
	manifestFile string
	workerID     uuid.UUID
	freeSlots    int
}

func manifestOperation(manifest []byte) (string, error) {
	var doc struct {
		Capabilities []struct {
			Legacy *struct {
				Operation string `json:"operation"`
				Engine    string `json:"engine"`
			} `json:"legacy"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(manifest, &doc); err != nil {
		return "", errors.New("archive protocol manifest")
	}
	if len(doc.Capabilities) != 1 || doc.Capabilities[0].Legacy == nil {
		return "", errors.New("archive protocol manifest")
	}
	legacy := doc.Capabilities[0].Legacy
	if legacy.Operation != "archive" || legacy.Engine != "archive" {
		return "", errors.New("archive protocol manifest")
	}
	return legacy.Operation, nil
}

func loadProtocolDial() (protocolDial, error) {
	values := []string{
		os.Getenv(envProtocolCoreURL),
		os.Getenv(envProtocolCert),
		os.Getenv(envProtocolKey),
		os.Getenv(envProtocolCA),
		os.Getenv(envProtocolWorkerID),
		os.Getenv(envProtocolManifest),
	}
	present := 0
	for _, value := range values {
		if value != "" {
			present++
		}
	}
	if present != len(values) {
		return protocolDial{}, errors.New("archive protocol dial environment is incomplete")
	}
	core, err := url.Parse(values[0])
	if err != nil || !core.IsAbs() || core.Scheme != "https" || core.Hostname() == "" {
		return protocolDial{}, errors.New("ARCHIVE_PROTOCOL_CORE_URL must be an absolute https url")
	}
	workerID, err := uuid.Parse(values[4])
	if err != nil || workerID.String() != values[4] {
		return protocolDial{}, errors.New("ARCHIVE_PROTOCOL_WORKER_ID must be a uuid")
	}
	names := []string{envProtocolCert, envProtocolKey, envProtocolCA, envProtocolManifest}
	paths := []string{values[1], values[2], values[3], values[5]}
	for i, path := range paths {
		info, statErr := os.Stat(path)
		if statErr != nil || !info.Mode().IsRegular() {
			return protocolDial{}, fmt.Errorf("%s must be a file", names[i])
		}
	}
	slots, err := archiveFreeSlots()
	if err != nil {
		return protocolDial{}, err
	}
	return protocolDial{
		ready:        true,
		core:         core,
		certFile:     values[1],
		keyFile:      values[2],
		caFile:       values[3],
		manifestFile: values[5],
		workerID:     workerID,
		freeSlots:    slots,
	}, nil
}

func archiveFreeSlots() (int, error) {
	raw := os.Getenv("ARCHIVE_WORKER_CONCURRENCY")
	if raw == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(firstField(raw))
	if err != nil || n != 1 {
		return 0, errors.New("ARCHIVE_WORKER_CONCURRENCY must be 1")
	}
	return 1, nil
}

func firstField(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			return s[:i]
		}
	}
	return s
}

type protocolClient struct {
	core         *url.URL
	coreHTTP     *http.Client
	fileHTTP     *http.Client
	workerID     uuid.UUID
	manifestSHA  string
	freeSlots    int
	operation    string
	sessionID    string
	sessionToken string
	leaseSeconds int
	pullWait     int
	beatEvery    time.Duration
	pack         func(io.Writer, []zippack.Member) error

	mu         sync.Mutex
	active     *liveAttempt
	draining   bool
	sessionErr error
	term       chan struct{}
}

func newProtocolClient(dial protocolDial) (*protocolClient, error) {
	cert, err := tls.LoadX509KeyPair(dial.certFile, dial.keyFile)
	if err != nil {
		return nil, errors.New("archive protocol client certificate")
	}
	caPEM, err := os.ReadFile(dial.caFile)
	if err != nil {
		return nil, errors.New("archive protocol client ca")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("archive protocol client ca")
	}
	manifest, err := os.ReadFile(dial.manifestFile)
	if err != nil {
		return nil, errors.New("archive protocol manifest")
	}
	operation, err := manifestOperation(manifest)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(manifest)
	coreTLS := protocolTLS(pool, cert, dial.core.Hostname())
	fileTLS := protocolTLS(pool, cert, "")
	return &protocolClient{
		core:        dial.core,
		coreHTTP:    protocolHTTP(coreTLS),
		fileHTTP:    protocolHTTP(fileTLS),
		workerID:    dial.workerID,
		manifestSHA: hex.EncodeToString(sum[:]),
		freeSlots:   dial.freeSlots,
		operation:   operation,
		term:        make(chan struct{}),
	}, nil
}

func protocolTLS(pool *x509.CertPool, cert tls.Certificate, serverName string) *tls.Config {
	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		RootCAs:                pool,
		Certificates:           []tls.Certificate{cert},
		CurvePreferences:       []tls.CurveID{tls.X25519, tls.CurveP256},
		SessionTicketsDisabled: true,
		Renegotiation:          tls.RenegotiateNever,
		VerifyConnection:       protocolSuiteOK,
	}
	if serverName != "" {
		cfg.ServerName = serverName
	}
	return cfg
}

func protocolHTTP(cfg *tls.Config) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: cfg,
			Proxy:           nil,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errOriginRejected
		},
	}
}

func (c *protocolClient) close() {
	c.coreHTTP.CloseIdleConnections()
	c.fileHTTP.CloseIdleConnections()
}

func runProtocol(ctx context.Context, dial protocolDial) error {
	client, err := newProtocolClient(dial)
	if err != nil {
		return err
	}
	defer client.close()
	err = client.loop(ctx)
	if err == nil || (ctx.Err() != nil && !errors.Is(err, errSessionClosed)) {
		return nil
	}
	return scrubURL(err)
}

func (c *protocolClient) loop(ctx context.Context) error {
	hello, err := c.hello(ctx)
	if err != nil {
		return err
	}
	c.beatEvery = heartbeatEvery(hello.HeartbeatIntervalSeconds)
	sessionCtx, cancelSession := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.heartbeatLoop(sessionCtx)
	}()
	defer func() {
		cancelSession()
		wg.Wait()
	}()
	if hello.Control.Drain {
		return c.deleteSession(ctx)
	}
	if hello.Control.Terminate {
		return nil
	}
	for {
		if err := c.sessionFailure(); err != nil {
			return err
		}
		if ctx.Err() != nil || c.sessionTerminating() {
			return nil
		}
		if c.sessionDraining() {
			return c.deleteSession(ctx)
		}
		pullCtx, cancelPull := context.WithCancel(ctx)
		go func() {
			select {
			case <-c.term:
				cancelPull()
			case <-pullCtx.Done():
			}
		}()
		pull, err := c.pull(pullCtx)
		cancelPull()
		if err := c.sessionFailure(); err != nil {
			return err
		}
		if c.sessionTerminating() {
			return nil
		}
		if ctx.Err() != nil && !errors.Is(err, errSessionClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(pull.Assignments) == 0 {
			if pull.Control.Terminate {
				return nil
			}
			if pull.Control.Drain || c.sessionDraining() {
				return c.deleteSession(ctx)
			}
			select {
			case <-ctx.Done():
				return nil
			case <-c.term:
				if err := c.sessionFailure(); err != nil {
					return err
				}
				return nil
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		for _, asgn := range pull.Assignments {
			if err := c.runAssignment(ctx, asgn, pull.Control); err != nil {
				return err
			}
			if err := c.sessionFailure(); err != nil {
				return err
			}
			if pull.Control.Terminate || c.sessionTerminating() {
				return nil
			}
			if pull.Control.Drain || c.sessionDraining() {
				return c.deleteSession(ctx)
			}
		}
	}
}

func heartbeatEvery(seconds int) time.Duration {
	if seconds <= 0 {
		return 10 * time.Second
	}
	return time.Duration(seconds) * time.Second
}

func (c *protocolClient) heartbeatLoop(ctx context.Context) {
	sampler := workertelemetry.New()
	timer := time.NewTimer(c.beatEvery)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			if errors.Is(c.postHeartbeat(ctx, sampler.Heartbeat()), errSessionClosed) {
				return
			}
			timer.Reset(c.beatEvery)
		}
	}
}

func (c *protocolClient) postHeartbeat(ctx context.Context, body []byte) error {
	raw, err := c.postCore(
		ctx,
		"/worker/v1/sessions/"+url.PathEscape(c.sessionID)+"/heartbeat",
		body,
		c.sessionToken,
		"",
		false,
		terminalReportTimeout,
	)
	if errors.Is(err, errSessionClosed) {
		c.noteSessionClosed()
		return errSessionClosed
	}
	if err != nil {
		return nil
	}
	var resp struct {
		Control controlJSON `json:"control"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return nil
	}
	c.applyHeartbeat(resp.Control)
	return nil
}

func (c *protocolClient) noteSessionClosed() {
	c.mu.Lock()
	if c.sessionErr == nil {
		c.sessionErr = errSessionClosed
	}
	c.closeTermLocked()
	run := c.active
	c.mu.Unlock()
	if run == nil {
		return
	}
	run.flag.claim("session_closed", errSessionClosed)
	run.cancel(errSessionClosed)
}

func (c *protocolClient) sessionFailure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionErr
}

func (c *protocolClient) applyHeartbeat(ctrl controlJSON) {
	c.mu.Lock()
	if ctrl.Drain {
		c.draining = true
	}
	run := c.active
	if ctrl.Terminate {
		c.closeTermLocked()
	}
	c.mu.Unlock()
	if ctrl.Terminate {
		if run != nil {
			c.stopAttempt(run.parent, run.cancel, run.flag, run.asgn, "terminate", errSessionTerminated)
		}
		return
	}
	if run == nil {
		return
	}
	if containsID(ctrl.CancelAttemptIDs, run.asgn.AttemptID) {
		c.stopAttempt(run.parent, run.cancel, run.flag, run.asgn, "cancel", errors.New("cancel"))
	}
}

func (c *protocolClient) markTerminated() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeTermLocked()
}

func (c *protocolClient) closeTermLocked() {
	select {
	case <-c.term:
	default:
		close(c.term)
	}
}

func (c *protocolClient) sessionTerminating() bool {
	select {
	case <-c.term:
		return true
	default:
		return false
	}
}

func (c *protocolClient) sessionDraining() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.draining
}

func (c *protocolClient) setActive(run *liveAttempt) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionErr != nil {
		return c.sessionErr
	}
	select {
	case <-c.term:
		return errSessionTerminated
	default:
	}
	c.active = run
	return nil
}

func (c *protocolClient) clearActive() {
	c.mu.Lock()
	c.active = nil
	c.mu.Unlock()
}

func (c *protocolClient) deleteSession(ctx context.Context) error {
	target, err := url.JoinPath(c.core.String(), "worker/v1/sessions", c.sessionID)
	if err != nil {
		return err
	}
	tryCtx, cancel := context.WithTimeout(ctx, terminalReportTimeout)
	defer cancel()
	_, err = c.do(
		tryCtx,
		c.coreHTTP,
		http.MethodDelete,
		target,
		[]byte(`{"protocol_version":2}`),
		c.sessionToken,
		"",
		"",
		maxProtocolJSONBytes,
	)
	return err
}

type liveAttempt struct {
	asgn   assignmentJSON
	parent context.Context
	cancel context.CancelCauseFunc
	flag   *stopFlag
}

type controlJSON struct {
	CancelAttemptIDs []string `json:"cancel_attempt_ids"`
	Drain            bool     `json:"drain"`
	Terminate        bool     `json:"terminate"`
}

type helloJSON struct {
	SessionID                string      `json:"session_id"`
	SessionToken             string      `json:"session_token"`
	LeaseSeconds             int         `json:"lease_seconds"`
	PullWaitSeconds          int         `json:"pull_wait_seconds"`
	HeartbeatIntervalSeconds int         `json:"heartbeat_interval_seconds"`
	Control                  controlJSON `json:"control"`
}

type helloRequestJSON struct {
	ProtocolVersion int    `json:"protocol_version"`
	WorkerID        string `json:"worker_id"`
	ManifestSHA256  string `json:"manifest_sha256"`
	FreeSlots       int    `json:"free_slots"`
}

func (c *protocolClient) hello(ctx context.Context) (helloJSON, error) {
	body, err := json.Marshal(helloRequestJSON{
		ProtocolVersion: protocolVersion,
		WorkerID:        c.workerID.String(),
		ManifestSHA256:  c.manifestSHA,
		FreeSlots:       c.freeSlots,
	})
	if err != nil {
		return helloJSON{}, err
	}
	raw, err := c.postCore(ctx, "/worker/v1/sessions", body, "", "", false, helloTimeout)
	if err != nil {
		return helloJSON{}, err
	}
	var hello helloJSON
	if err := json.Unmarshal(raw, &hello); err != nil || hello.SessionID == "" || hello.SessionToken == "" {
		return helloJSON{}, errors.New("hello")
	}
	c.sessionID = hello.SessionID
	c.sessionToken = hello.SessionToken
	c.leaseSeconds = hello.LeaseSeconds
	c.pullWait = hello.PullWaitSeconds
	return hello, nil
}

type pullRequestJSON struct {
	ProtocolVersion int    `json:"protocol_version"`
	PullRequestID   string `json:"pull_request_id"`
	FreeSlots       int    `json:"free_slots"`
	WaitSeconds     int    `json:"wait_seconds"`
}

type fileLinkJSON struct {
	Role      string `json:"role"`
	Ordinal   int    `json:"ordinal"`
	Format    string `json:"format"`
	Href      string `json:"href"`
	ExpiresAt string `json:"expires_at"`
	SizeBytes *int64 `json:"size_bytes,omitempty"`
}

type assignmentJSON struct {
	JobID             string          `json:"job_id"`
	StepID            string          `json:"step_id"`
	AttemptID         string          `json:"attempt_id"`
	AttemptToken      string          `json:"attempt_token"`
	CapabilityID      string          `json:"capability_id"`
	CapabilityVersion int             `json:"capability_version"`
	AttemptDeadline   string          `json:"attempt_deadline"`
	LeaseExpiresAt    string          `json:"lease_expires_at"`
	Limits            limitsJSON      `json:"limits"`
	Inputs            []fileLinkJSON  `json:"inputs"`
	Outputs           []fileLinkJSON  `json:"outputs"`
	Parameters        json.RawMessage `json:"parameters,omitempty"`
}

type limitsJSON struct {
	MaxOutputBytes int64 `json:"max_output_bytes"`
}

type pullResponseJSON struct {
	Assignments []assignmentJSON `json:"assignments"`
	Control     controlJSON      `json:"control"`
}

func (c *protocolClient) pull(ctx context.Context) (pullResponseJSON, error) {
	wait := c.pullWait
	if wait < 0 {
		wait = 0
	}
	if wait > 20 {
		wait = 20
	}
	body, err := json.Marshal(pullRequestJSON{
		ProtocolVersion: protocolVersion,
		PullRequestID:   uuid.NewString(),
		FreeSlots:       c.freeSlots,
		WaitSeconds:     wait,
	})
	if err != nil {
		return pullResponseJSON{}, err
	}
	budget := time.Duration(wait)*time.Second + pullGrace
	raw, err := c.postCore(
		ctx,
		"/worker/v1/sessions/"+url.PathEscape(c.sessionID)+"/pull",
		body,
		c.sessionToken,
		"",
		true,
		budget,
	)
	if err != nil {
		var status *statusError
		if errors.As(err, &status) && status.code == "rate_limited" {
			select {
			case <-ctx.Done():
				return pullResponseJSON{}, ctx.Err()
			case <-time.After(time.Second):
			}
			return c.pull(ctx)
		}
		return pullResponseJSON{}, err
	}
	var pull pullResponseJSON
	if err := json.Unmarshal(raw, &pull); err != nil {
		return pullResponseJSON{}, errors.New("pull")
	}
	if pull.Assignments == nil {
		pull.Assignments = []assignmentJSON{}
	}
	return pull, nil
}

func (c *protocolClient) runAssignment(ctx context.Context, asgn assignmentJSON, ctrl controlJSON) (err error) {
	if ctrl.Terminate {
		return c.postStopped(ctx, asgn, "terminate")
	}
	if containsID(ctrl.CancelAttemptIDs, asgn.AttemptID) {
		return c.postStopped(ctx, asgn, "cancel")
	}
	if extractionAssignment(asgn.Parameters) {
		return c.runExtraction(ctx, asgn)
	}
	if asgn.AttemptID == "" || asgn.AttemptToken == "" {
		return errors.New("assignment")
	}
	out, ok := assignmentOutputs(asgn.Outputs)
	if !ok {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}
	sources, srcErr := sourceLinks(asgn.Inputs)
	if srcErr != nil {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}
	for _, link := range sources {
		if _, hrefErr := requireHTTPS(link.Href); hrefErr != nil {
			return hrefErr
		}
	}
	if _, hrefErr := requireHTTPS(out.Href); hrefErr != nil {
		return hrefErr
	}
	paths, pathErr := memberPaths(asgn.Parameters, len(sources))
	if pathErr != nil {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}
	deadline, deadlineErr := time.Parse(time.RFC3339Nano, asgn.AttemptDeadline)
	if deadlineErr != nil {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}
	leaseUntil, leaseErr := time.Parse(time.RFC3339Nano, asgn.LeaseExpiresAt)
	if leaseErr != nil {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}

	bounded, cancelDeadline := context.WithDeadline(ctx, deadline)
	attemptCtx, cancelAttempt := context.WithCancelCause(bounded)
	var flag stopFlag
	active := &liveAttempt{asgn: asgn, parent: ctx, cancel: cancelAttempt, flag: &flag}
	if activeErr := c.setActive(active); activeErr != nil {
		cancelAttempt(activeErr)
		cancelDeadline()
		if errors.Is(activeErr, errSessionClosed) {
			return activeErr
		}
		return c.postStopped(ctx, asgn, "terminate")
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.renewLoop(ctx, attemptCtx, cancelAttempt, &flag, asgn, leaseUntil, deadline)
	}()

	var (
		dir    string
		staged []*os.File
	)
	defer func() {
		c.clearActive()
		cancelAttempt(context.Canceled)
		cancelDeadline()
		wg.Wait()
		if dir == "" {
			return
		}
		cerr := removeArchiveScratch(dir, staged)
		if cerr != nil && err == nil {
			err = fmt.Errorf("remove archive scratch: %w", cerr)
		}
	}()

	if done, stopErr := c.alreadyStopped(ctx, &flag); done {
		return stopErr
	}
	if sizes, known := knownInputSizes(sources); known {
		if limitErr := archiveScratchLimit(sizes, paths, asgn.Limits.MaxOutputBytes); limitErr != nil {
			return c.fail(ctx, asgn, "engine_error", limitErr.Error())
		}
	}

	var mkErr error
	dir, mkErr = os.MkdirTemp("", "octoconv-archive-")
	if mkErr != nil {
		return c.fail(ctx, asgn, archiveEngineCode(mkErr), safeMessage(mkErr))
	}
	members := make([]zippack.Member, len(sources))
	verified := make([]int64, 0, len(sources))
	for i, link := range sources {
		if done, stopErr := c.alreadyStopped(ctx, &flag); done {
			return stopErr
		}
		payload, getErr := c.getFile(attemptCtx, link.Href)
		if done, stopErr := c.alreadyStopped(ctx, &flag); done {
			return stopErr
		}
		if getErr != nil {
			if errors.Is(getErr, errOriginRejected) {
				return errOriginRejected
			}
			return c.fail(ctx, asgn, archiveEngineCode(getErr), safeMessage(getErr))
		}
		verified = append(verified, int64(len(payload)))
		ordinalPath := filepath.Join(dir, strconv.Itoa(link.Ordinal))
		if writeErr := os.WriteFile(ordinalPath, payload, 0o600); writeErr != nil {
			return c.fail(ctx, asgn, archiveEngineCode(writeErr), safeMessage(writeErr))
		}
		stagedFile, openErr := os.Open(ordinalPath)
		if openErr != nil {
			return c.fail(ctx, asgn, archiveEngineCode(openErr), safeMessage(openErr))
		}
		staged = append(staged, stagedFile)
		members[i] = zippack.Member{Name: paths[link.Ordinal], Body: stagedFile}
	}

	if progressErr := c.postInputProgress(ctx, attemptCtx, &flag, asgn, verified); progressErr != nil {
		return progressErr
	}
	if limitErr := archiveScratchLimit(verified, paths, asgn.Limits.MaxOutputBytes); limitErr != nil {
		return c.fail(ctx, asgn, "engine_error", limitErr.Error())
	}

	zipPath := filepath.Join(dir, "packed")
	zipFile, createErr := os.OpenFile(zipPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if createErr != nil {
		return c.fail(ctx, asgn, archiveEngineCode(createErr), safeMessage(createErr))
	}
	packErr := c.packMembers(zipFile, members)
	closeErr := zipFile.Close()
	if packErr != nil || closeErr != nil {
		if done, stopErr := c.alreadyStopped(ctx, &flag); done {
			return stopErr
		}
		report := packErr
		if report == nil {
			report = closeErr
		}
		return c.fail(ctx, asgn, archiveEngineCode(report), safeMessage(report))
	}

	info, statErr := os.Stat(zipPath)
	if statErr != nil {
		return c.fail(ctx, asgn, archiveEngineCode(statErr), safeMessage(statErr))
	}
	if asgn.Limits.MaxOutputBytes > 0 && info.Size() > asgn.Limits.MaxOutputBytes {
		return c.fail(ctx, asgn, "engine_error", "output too large")
	}
	produced, readErr := os.ReadFile(zipPath)
	if readErr != nil {
		return c.fail(ctx, asgn, archiveEngineCode(readErr), safeMessage(readErr))
	}
	if done, stopErr := c.alreadyStopped(ctx, &flag); done {
		return stopErr
	}
	if putErr := c.putFile(attemptCtx, out.Href, produced, zipContentType); putErr != nil {
		if done, stopErr := c.alreadyStopped(ctx, &flag); done {
			return stopErr
		}
		if errors.Is(putErr, errOriginRejected) {
			return errOriginRejected
		}
		return c.fail(ctx, asgn, archiveEngineCode(putErr), safeMessage(putErr))
	}
	if !flag.claim("complete", nil) {
		if errors.Is(flag.cause(), errSessionClosed) {
			return errSessionClosed
		}
		return nil
	}
	completeBody, marshalErr := json.Marshal(completeJSON{
		ProtocolVersion: protocolVersion,
		Artifacts:       []artifactJSON{artifactFor("primary", out.Ordinal, out.Format, produced)},
	})
	if marshalErr != nil {
		return marshalErr
	}
	_, err = c.postCore(
		ctx,
		"/worker/v1/attempts/"+url.PathEscape(asgn.AttemptID)+"/complete",
		completeBody,
		c.sessionToken,
		asgn.AttemptToken,
		true,
		terminalReportTimeout,
	)
	if errors.Is(err, errAttemptNotActive) {
		return c.lostLease(ctx, &flag, asgn)
	}
	return err
}

func (c *protocolClient) packMembers(w io.Writer, members []zippack.Member) error {
	if c.pack != nil {
		return c.pack(w, members)
	}
	return zippack.Pack(w, members)
}

func knownInputSizes(links []fileLinkJSON) ([]int64, bool) {
	sizes := make([]int64, len(links))
	for i, link := range links {
		if link.SizeBytes == nil {
			return nil, false
		}
		sizes[i] = *link.SizeBytes
	}
	return sizes, true
}

func addNonNeg(sum, extra int64) (int64, bool) {
	if extra < 0 || sum > math.MaxInt64-extra {
		return 0, false
	}
	return sum + extra, true
}

func expectedStoreSize(payload int64, names []string) (int64, bool) {
	total, ok := addNonNeg(payload, zipEndRecordLen)
	if !ok {
		return 0, false
	}
	for _, name := range names {
		per := int64(zipLocalHeaderLen + zipDataDescriptorLen + zipCentralHeaderLen)
		nameBytes := int64(len(name))
		per, ok = addNonNeg(per, nameBytes)
		if !ok {
			return 0, false
		}
		per, ok = addNonNeg(per, nameBytes)
		if !ok {
			return 0, false
		}
		total, ok = addNonNeg(total, per)
		if !ok {
			return 0, false
		}
	}
	return total, true
}

func archiveScratchLimit(sizes []int64, names []string, outputCeiling int64) error {
	if len(sizes) != len(names) {
		return errInputSize
	}
	var payload int64
	for _, size := range sizes {
		next, ok := addNonNeg(payload, size)
		if !ok {
			return errInputSize
		}
		payload = next
	}
	store, ok := expectedStoreSize(payload, names)
	if !ok {
		return errScratchBudget
	}
	combined, ok := addNonNeg(payload, store)
	if !ok || combined > archiveScratchBudget {
		return errScratchBudget
	}
	if outputCeiling > 0 && store > outputCeiling {
		return errOutputTooLarge
	}
	return nil
}

func removeArchiveScratch(dir string, files []*os.File) error {
	errs := make([]error, 0)
	for _, file := range files {
		if file == nil {
			continue
		}
		if err := file.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if dir != "" {
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func artifactFor(role string, ordinal int, format string, body []byte) artifactJSON {
	sum := sha256.Sum256(body)
	return artifactJSON{
		Role:        role,
		Ordinal:     ordinal,
		Format:      format,
		ContentType: zipContentType,
		SHA256:      hex.EncodeToString(sum[:]),
		ByteSize:    int64(len(body)),
	}
}

func memberPaths(raw json.RawMessage, n int) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if n < 1 || len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("paths")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var doc struct {
		Paths []string `json:"paths"`
	}
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("paths")
	}
	if len(doc.Paths) != n {
		return nil, errors.New("paths")
	}
	if err := zippack.Validate(doc.Paths); err != nil {
		return nil, err
	}
	return doc.Paths, nil
}

func sourceLinks(links []fileLinkJSON) ([]fileLinkJSON, error) {
	n := len(links)
	if n == 0 || n > maxArchiveMembers {
		return nil, errors.New("assignment")
	}
	ordered := make([]fileLinkJSON, n)
	seen := make([]bool, n)
	for _, link := range links {
		badRole := link.Role != "source" || link.Href == ""
		badOrdinal := link.Ordinal < 0 || link.Ordinal >= n || seen[link.Ordinal]
		if badRole || badOrdinal {
			return nil, errors.New("assignment")
		}
		seen[link.Ordinal] = true
		ordered[link.Ordinal] = link
	}
	return ordered, nil
}

func extractionAssignment(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return false
	}
	if _, ok := obj["paths"]; ok {
		return false
	}
	_, ok := obj["archive_extraction"]
	return ok
}

func extractionOutputs(links []fileLinkJSON) ([]fileLinkJSON, bool) {
	n := len(links)
	if n == 0 || n > maxArchiveMembers {
		return nil, false
	}
	ordered := make([]fileLinkJSON, n)
	seen := make([]bool, n)
	format := ""
	for _, link := range links {
		if link.Role != "primary" || link.Href == "" || link.Format == "" || link.Ordinal < 0 || link.Ordinal >= n || seen[link.Ordinal] {
			return nil, false
		}
		if format == "" {
			format = link.Format
		}
		if link.Format != format {
			return nil, false
		}
		seen[link.Ordinal] = true
		ordered[link.Ordinal] = link
	}
	return ordered, true
}

func memberContentType(format string) string {
	format = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))
	switch format {
	case "jpeg":
		format = "jpg"
	case "tif":
		format = "tiff"
	case "htm":
		format = "html"
	case "tex":
		format = "latex"
	case "stp":
		format = "step"
	case "igs":
		format = "iges"
	}
	switch format {
	case "png":
		return "image/png"
	case "jpg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "heic":
		return "image/heic"
	case "tiff":
		return "image/tiff"
	case "pdf":
		return "application/pdf"
	case "docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case "xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case "pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case "dotx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.template"
	case "xltx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.template"
	case "potx":
		return "application/vnd.openxmlformats-officedocument.presentationml.template"
	case "ppsx":
		return "application/vnd.openxmlformats-officedocument.presentationml.slideshow"
	case "odt":
		return "application/vnd.oasis.opendocument.text"
	case "ods":
		return "application/vnd.oasis.opendocument.spreadsheet"
	case "odp":
		return "application/vnd.oasis.opendocument.presentation"
	case "html":
		return "text/html"
	case "md":
		return "text/markdown"
	case "rst":
		return "text/x-rst"
	case "org":
		return "text/plain"
	case "latex":
		return "application/x-latex"
	case "epub":
		return "application/epub+zip"
	case "step":
		return "model/step"
	case "iges":
		return "model/iges"
	case "stl":
		return "model/stl"
	case "svg":
		return "image/svg+xml"
	case "mp3":
		return "audio/mpeg"
	case "wav":
		return "audio/wav"
	case "m4a":
		return "audio/mp4"
	case "ogg":
		return "audio/ogg"
	case "txt":
		return "text/plain"
	case "hocr":
		return "text/html"
	case "alto":
		return "application/xml"
	case "srt":
		return "application/x-subrip"
	case "vtt":
		return "text/vtt"
	case "json":
		return "application/json"
	case "mp4":
		return "video/mp4"
	case "mov":
		return "video/quicktime"
	case "avi":
		return "video/x-msvideo"
	case "mkv":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "zip":
		return "application/zip"
	default:
		return "application/octet-stream"
	}
}

func (c *protocolClient) runExtraction(ctx context.Context, asgn assignmentJSON) (err error) {
	if asgn.AttemptID == "" || asgn.AttemptToken == "" {
		return errors.New("assignment")
	}
	outputs, ok := extractionOutputs(asgn.Outputs)
	if !ok {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}
	sources, srcErr := sourceLinks(asgn.Inputs)
	if srcErr != nil || len(sources) != 1 {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}
	for _, link := range sources {
		if _, hrefErr := requireHTTPS(link.Href); hrefErr != nil {
			return hrefErr
		}
	}
	for _, link := range outputs {
		if _, hrefErr := requireHTTPS(link.Href); hrefErr != nil {
			return hrefErr
		}
	}
	deadline, deadlineErr := time.Parse(time.RFC3339Nano, asgn.AttemptDeadline)
	if deadlineErr != nil {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}
	leaseUntil, leaseErr := time.Parse(time.RFC3339Nano, asgn.LeaseExpiresAt)
	if leaseErr != nil {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}

	bounded, cancelDeadline := context.WithDeadline(ctx, deadline)
	attemptCtx, cancelAttempt := context.WithCancelCause(bounded)
	var flag stopFlag
	active := &liveAttempt{asgn: asgn, parent: ctx, cancel: cancelAttempt, flag: &flag}
	if activeErr := c.setActive(active); activeErr != nil {
		cancelAttempt(activeErr)
		cancelDeadline()
		if errors.Is(activeErr, errSessionClosed) {
			return activeErr
		}
		return c.postStopped(ctx, asgn, "terminate")
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.renewLoop(ctx, attemptCtx, cancelAttempt, &flag, asgn, leaseUntil, deadline)
	}()

	var dir string
	defer func() {
		c.clearActive()
		cancelAttempt(context.Canceled)
		cancelDeadline()
		wg.Wait()
		if dir == "" {
			return
		}
		cerr := removeArchiveScratch(dir, nil)
		if cerr != nil && err == nil {
			err = fmt.Errorf("remove archive scratch: %w", cerr)
		}
	}()

	if done, stopErr := c.alreadyStopped(ctx, &flag); done {
		return stopErr
	}
	payload, getErr := c.getFile(attemptCtx, sources[0].Href)
	if done, stopErr := c.alreadyStopped(ctx, &flag); done {
		return stopErr
	}
	if getErr != nil {
		if errors.Is(getErr, errOriginRejected) {
			return errOriginRejected
		}
		return c.fail(ctx, asgn, archiveEngineCode(getErr), safeMessage(getErr))
	}
	var mkErr error
	dir, mkErr = os.MkdirTemp("", "octoconv-archive-")
	if mkErr != nil {
		return c.fail(ctx, asgn, archiveEngineCode(mkErr), safeMessage(mkErr))
	}
	names, members, unpackErr := zippack.Unpack(bytes.NewReader(payload), int64(len(payload)), archiveInputCeiling)
	if unpackErr != nil {
		return c.fail(ctx, asgn, archiveEngineCode(unpackErr), safeMessage(unpackErr))
	}
	if len(names) != len(outputs) || len(members) != len(outputs) {
		return c.fail(ctx, asgn, "engine_error", "assignment")
	}
	for i, body := range members {
		ordinalPath := filepath.Join(dir, strconv.Itoa(i))
		if writeErr := os.WriteFile(ordinalPath, body, 0o600); writeErr != nil {
			return c.fail(ctx, asgn, archiveEngineCode(writeErr), safeMessage(writeErr))
		}
	}
	sizes := make([]int64, len(members))
	for i, body := range members {
		sizes[i] = int64(len(body))
	}
	if progressErr := c.postInputProgress(ctx, attemptCtx, &flag, asgn, sizes); progressErr != nil {
		return progressErr
	}
	format := outputs[0].Format
	contentType := memberContentType(format)
	for i, body := range members {
		if done, stopErr := c.alreadyStopped(ctx, &flag); done {
			return stopErr
		}
		if putErr := c.putFile(attemptCtx, outputs[i].Href, body, contentType); putErr != nil {
			if done, stopErr := c.alreadyStopped(ctx, &flag); done {
				return stopErr
			}
			if errors.Is(putErr, errOriginRejected) {
				return errOriginRejected
			}
			return c.fail(ctx, asgn, archiveEngineCode(putErr), safeMessage(putErr))
		}
	}
	if !flag.claim("complete", nil) {
		if errors.Is(flag.cause(), errSessionClosed) {
			return errSessionClosed
		}
		return nil
	}
	arts := make([]artifactJSON, len(members))
	for i, body := range members {
		sum := sha256.Sum256(body)
		arts[i] = artifactJSON{
			Role:        "primary",
			Ordinal:     i,
			Format:      format,
			ContentType: contentType,
			SHA256:      hex.EncodeToString(sum[:]),
			ByteSize:    int64(len(body)),
		}
	}
	completeBody, marshalErr := json.Marshal(completeJSON{
		ProtocolVersion: protocolVersion,
		Artifacts:       arts,
	})
	if marshalErr != nil {
		return marshalErr
	}
	_, err = c.postCore(
		ctx,
		"/worker/v1/attempts/"+url.PathEscape(asgn.AttemptID)+"/complete",
		completeBody,
		c.sessionToken,
		asgn.AttemptToken,
		true,
		terminalReportTimeout,
	)
	if errors.Is(err, errAttemptNotActive) {
		return c.lostLease(ctx, &flag, asgn)
	}
	return err
}

func assignmentOutputs(links []fileLinkJSON) (fileLinkJSON, bool) {
	if len(links) != 1 {
		return fileLinkJSON{}, false
	}
	link := links[0]
	if link.Role != "primary" || link.Ordinal != 0 || link.Href == "" || link.Format != "zip" {
		return fileLinkJSON{}, false
	}
	return link, true
}

func (c *protocolClient) renewLoop(
	parent, attempt context.Context,
	cancelAttempt context.CancelCauseFunc,
	flag *stopFlag,
	asgn assignmentJSON,
	leaseUntil, deadline time.Time,
) {
	wait := renewEvery(c.leaseSeconds)
	if leaseCovers(leaseUntil, deadline) {
		wait = untilFire(leaseUntil)
	} else {
		wait = cappedWait(leaseUntil, wait)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	failures := 0
	for {
		select {
		case <-parent.Done():
			return
		case <-attempt.Done():
			return
		case <-timer.C:
			if parent.Err() != nil {
				return
			}
			if !leaseUntil.IsZero() && !time.Now().Before(leaseUntil) {
				c.stopAttempt(parent, cancelAttempt, flag, asgn, "lease_lost", errAttemptNotActive)
				return
			}
			if leaseCovers(leaseUntil, deadline) {
				timer.Reset(untilFire(leaseUntil))
				continue
			}
			next, ctrl, renewErr := c.renewUntil(attempt, asgn, leaseUntil)
			if parent.Err() != nil {
				return
			}
			if !leaseUntil.IsZero() && !time.Now().Before(leaseUntil) {
				c.stopAttempt(parent, cancelAttempt, flag, asgn, "lease_lost", errAttemptNotActive)
				return
			}
			if attempt.Err() != nil {
				return
			}
			if errors.Is(renewErr, errSessionClosed) {
				flag.claim("session_closed", errSessionClosed)
				cancelAttempt(errSessionClosed)
				return
			}
			if errors.Is(renewErr, errAttemptNotActive) {
				c.stopAttempt(parent, cancelAttempt, flag, asgn, "lease_lost", errAttemptNotActive)
				return
			}
			if renewErr != nil {
				failures++
				timer.Reset(renewRetryWait(leaseUntil, failures))
				continue
			}
			failures = 0
			if ctrl.Drain {
				c.mu.Lock()
				c.draining = true
				c.mu.Unlock()
			}
			if ctrl.Terminate {
				c.markTerminated()
				c.stopAttempt(parent, cancelAttempt, flag, asgn, "terminate", errSessionTerminated)
				return
			}
			if containsID(ctrl.CancelAttemptIDs, asgn.AttemptID) {
				c.stopAttempt(parent, cancelAttempt, flag, asgn, "cancel", errors.New("cancel"))
				return
			}
			if !next.IsZero() {
				leaseUntil = next
			}
			if leaseCovers(leaseUntil, deadline) {
				timer.Reset(untilFire(leaseUntil))
				continue
			}
			timer.Reset(cappedWait(leaseUntil, renewEvery(c.leaseSeconds)))
		}
	}
}

func renewRetryWait(leaseUntil time.Time, failures int) time.Duration {
	backoff := time.Second
	for n := 1; n < failures && backoff < 8*time.Second; n++ {
		backoff *= 2
	}
	if leaseUntil.IsZero() {
		return backoff
	}
	remaining := time.Until(leaseUntil)
	if remaining <= 0 {
		return 0
	}
	latest := remaining - leaseRenewSlack
	if latest < time.Millisecond {
		latest = remaining / 2
	}
	if latest < time.Millisecond {
		return 0
	}
	if backoff < latest {
		return backoff
	}
	return latest
}

// The renew timer has to fire while the lease is still open. The loop treats
// the expiry instant as already lost and does not POST /lease.
const leaseRenewSlack = 20 * time.Millisecond

func cappedWait(leaseUntil time.Time, interval time.Duration) time.Duration {
	if leaseUntil.IsZero() {
		return interval
	}
	remaining := time.Until(leaseUntil)
	if remaining <= 0 {
		return 0
	}
	latest := remaining - leaseRenewSlack
	if latest < time.Millisecond {
		latest = remaining / 2
	}
	if latest < time.Millisecond {
		return 0
	}
	if interval < latest {
		return interval
	}
	return latest
}

func leaseCovers(leaseUntil, deadline time.Time) bool {
	return !deadline.IsZero() && !leaseUntil.IsZero() && !leaseUntil.Before(deadline)
}

func untilFire(at time.Time) time.Duration {
	d := time.Until(at)
	if d < 0 {
		return 0
	}
	return d
}

func renewEvery(seconds int) time.Duration {
	if seconds <= 0 {
		return time.Millisecond
	}
	half := time.Duration(seconds) * time.Second / 2
	if half <= 0 {
		return time.Millisecond
	}
	return half
}

func (c *protocolClient) stopAttempt(
	parent context.Context,
	cancelAttempt context.CancelCauseFunc,
	flag *stopFlag,
	asgn assignmentJSON,
	reason string,
	cause error,
) {
	if parent.Err() != nil {
		return
	}
	claimed := flag.claim(reason, cause)
	cancelAttempt(cause)
	if !claimed {
		return
	}
	if stopErr := c.postStopped(parent, asgn, reason); stopErr != nil {
		log.Printf("archive protocol: %v", scrubURL(stopErr))
	}
}

func (c *protocolClient) lostLease(ctx context.Context, flag *stopFlag, asgn assignmentJSON) error {
	if flag.outcome() == "lease_lost" || flag.outcome() == "terminate" || flag.outcome() == "cancel" {
		return nil
	}
	if flag.claim("lease_lost", errAttemptNotActive) {
		return c.postStopped(ctx, asgn, "lease_lost")
	}
	if errors.Is(flag.cause(), errSessionClosed) {
		return errSessionClosed
	}
	return nil
}

func (c *protocolClient) alreadyStopped(ctx context.Context, flag *stopFlag) (bool, error) {
	if errors.Is(flag.cause(), errSessionClosed) {
		return true, errSessionClosed
	}
	if flag.outcome() != "" && flag.outcome() != "complete" {
		return true, nil
	}
	if ctx.Err() != nil {
		return true, nil
	}
	return false, nil
}

type leaseResponseJSON struct {
	LeaseExpiresAt string      `json:"lease_expires_at"`
	Control        controlJSON `json:"control"`
}

func (c *protocolClient) renewUntil(
	attempt context.Context,
	asgn assignmentJSON,
	leaseUntil time.Time,
) (time.Time, controlJSON, error) {
	renewCtx := attempt
	if !leaseUntil.IsZero() {
		var cancel context.CancelFunc
		renewCtx, cancel = context.WithDeadline(attempt, leaseUntil)
		defer cancel()
	}
	return c.renew(renewCtx, asgn)
}

func (c *protocolClient) renew(ctx context.Context, asgn assignmentJSON) (time.Time, controlJSON, error) {
	body := []byte(`{"protocol_version":2}`)
	raw, err := c.postCore(
		ctx,
		"/worker/v1/attempts/"+url.PathEscape(asgn.AttemptID)+"/lease",
		body,
		c.sessionToken,
		asgn.AttemptToken,
		false,
		0,
	)
	if err != nil {
		return time.Time{}, controlJSON{}, err
	}
	var lease leaseResponseJSON
	if err := json.Unmarshal(raw, &lease); err != nil {
		return time.Time{}, controlJSON{}, errors.New("lease")
	}
	when, err := time.Parse(time.RFC3339Nano, lease.LeaseExpiresAt)
	if err != nil {
		return time.Time{}, lease.Control, nil
	}
	return when, lease.Control, nil
}

type progressJSON struct {
	ProtocolVersion int  `json:"protocol_version"`
	Percent         *int `json:"percent"`
}

func (c *protocolClient) postInputProgress(
	ctx, attemptCtx context.Context,
	flag *stopFlag,
	asgn assignmentJSON,
	sizes []int64,
) error {
	var meter zippack.Meter
	var total int64
	known := true
	for _, size := range sizes {
		if size < 0 || total > (1<<62)-size {
			known = false
			break
		}
		total += size
	}
	if !known {
		pct, post := zippack.Percent(&meter, 0, 0, false)
		if !post {
			return nil
		}
		_, err := c.reportProgress(ctx, attemptCtx, flag, asgn, pct)
		return err
	}
	var processed int64
	for _, size := range sizes {
		if processed > (1<<62)-size {
			pct, post := zippack.Percent(&meter, processed, total, false)
			if !post {
				return nil
			}
			_, err := c.reportProgress(ctx, attemptCtx, flag, asgn, pct)
			return err
		}
		processed += size
		pct, post := zippack.Percent(&meter, processed, total, true)
		if !post {
			continue
		}
		stopped, err := c.reportProgress(ctx, attemptCtx, flag, asgn, pct)
		if stopped || err != nil {
			return err
		}
	}
	return nil
}

func (c *protocolClient) reportProgress(
	ctx, attemptCtx context.Context,
	flag *stopFlag,
	asgn assignmentJSON,
	percent *int,
) (bool, error) {
	err := c.postProgress(attemptCtx, asgn, percent)
	if err == nil {
		return false, nil
	}
	if done, stopErr := c.alreadyStopped(ctx, flag); done {
		return true, stopErr
	}
	if errors.Is(err, errAttemptNotActive) {
		return true, c.lostLease(ctx, flag, asgn)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true, c.fail(ctx, asgn, archiveEngineCode(err), safeMessage(err))
	}
	return false, err
}

func (c *protocolClient) postProgress(ctx context.Context, asgn assignmentJSON, percent *int) error {
	if percent != nil && (*percent < 0 || *percent > 99) {
		return errors.New("progress")
	}
	body, err := json.Marshal(progressJSON{ProtocolVersion: protocolVersion, Percent: percent})
	if err != nil {
		return err
	}
	_, err = c.postCore(
		ctx,
		"/worker/v1/attempts/"+url.PathEscape(asgn.AttemptID)+"/progress",
		body,
		c.sessionToken,
		asgn.AttemptToken,
		false,
		0,
	)
	if err == nil {
		return nil
	}
	var status *statusError
	if errors.As(err, &status) && status.status == http.StatusTooManyRequests {
		return nil
	}
	return err
}

type failJSON struct {
	ProtocolVersion int    `json:"protocol_version"`
	EngineCode      string `json:"engine_code"`
	Message         string `json:"message"`
}

func (c *protocolClient) fail(ctx context.Context, asgn assignmentJSON, code, message string) error {
	if ctx.Err() != nil {
		return nil
	}
	if code != "timeout" && code != "engine_error" {
		code = "engine_error"
	}
	if message == "" {
		message = "archive failed"
	}
	body, err := json.Marshal(failJSON{ProtocolVersion: protocolVersion, EngineCode: code, Message: message})
	if err != nil {
		return err
	}
	_, err = c.postCore(
		ctx,
		"/worker/v1/attempts/"+url.PathEscape(asgn.AttemptID)+"/fail",
		body,
		c.sessionToken,
		asgn.AttemptToken,
		false,
		terminalReportTimeout,
	)
	return err
}

type stoppedJSON struct {
	ProtocolVersion int    `json:"protocol_version"`
	Reason          string `json:"reason"`
}

func (c *protocolClient) postStopped(ctx context.Context, asgn assignmentJSON, reason string) error {
	if ctx.Err() != nil {
		return nil
	}
	notify, cancel := context.WithTimeout(ctx, stoppedNotifyTimeout)
	defer cancel()
	body, err := json.Marshal(stoppedJSON{ProtocolVersion: protocolVersion, Reason: reason})
	if err != nil {
		return err
	}
	_, err = c.postCore(
		notify,
		"/worker/v1/attempts/"+url.PathEscape(asgn.AttemptID)+"/stopped",
		body,
		c.sessionToken,
		asgn.AttemptToken,
		false,
		0,
	)
	if errors.Is(err, errAttemptNotActive) {
		return nil
	}
	return err
}

type completeJSON struct {
	ProtocolVersion int            `json:"protocol_version"`
	Artifacts       []artifactJSON `json:"artifacts"`
}

type artifactJSON struct {
	Role        string `json:"role"`
	Ordinal     int    `json:"ordinal"`
	Format      string `json:"format"`
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
	ByteSize    int64  `json:"byte_size"`
}

func (c *protocolClient) getFile(ctx context.Context, href string) ([]byte, error) {
	if _, err := requireHTTPS(href); err != nil {
		return nil, err
	}
	return c.do(
		ctx,
		c.fileHTTP,
		http.MethodGet,
		href,
		nil,
		"",
		"",
		"",
		maxProtocolFileBytes,
	)
}

func (c *protocolClient) putFile(ctx context.Context, href string, body []byte, contentType string) error {
	if _, err := requireHTTPS(href); err != nil {
		return err
	}
	_, err := c.do(
		ctx,
		c.fileHTTP,
		http.MethodPut,
		href,
		body,
		"",
		"",
		contentType,
		maxProtocolJSONBytes,
	)
	return err
}

func (c *protocolClient) postCore(
	ctx context.Context,
	path string,
	body []byte,
	bearer, attempt string,
	retry bool,
	perTry time.Duration,
) ([]byte, error) {
	target, err := url.JoinPath(c.core.String(), strings.TrimPrefix(path, "/"))
	if err != nil {
		return nil, err
	}
	attempts := 1
	if retry {
		attempts = 2
	}
	var last error
	for try := 0; try < attempts; try++ {
		raw, err := func() ([]byte, error) {
			tryCtx := ctx
			if perTry > 0 {
				var cancel context.CancelFunc
				tryCtx, cancel = context.WithTimeout(ctx, perTry)
				defer cancel()
			}
			return c.do(
				tryCtx,
				c.coreHTTP,
				http.MethodPost,
				target,
				body,
				bearer,
				attempt,
				"",
				maxProtocolJSONBytes,
			)
		}()
		if err == nil {
			return raw, nil
		}
		last = err
		sessionGone := errors.Is(err, errSessionClosed) || errors.Is(err, errAttemptNotActive)
		if ctx.Err() != nil || sessionGone || errors.Is(err, errOriginRejected) {
			return nil, err
		}
		var status *statusError
		if errors.As(err, &status) {
			return nil, err
		}
	}
	return nil, last
}

type statusError struct {
	status int
	code   string
}

func (e *statusError) Error() string {
	if e.code != "" {
		return e.code
	}
	return fmt.Sprintf("status %d", e.status)
}

func (c *protocolClient) do(
	ctx context.Context,
	client *http.Client,
	method, rawURL string,
	body []byte,
	bearer, attempt, contentType string,
	limit int64,
) ([]byte, error) {
	if _, err := requireHTTPS(rawURL); err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if attempt != "" {
		req.Header.Set("Octoconv-Attempt", attempt)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(payload)) > limit {
		return nil, errors.New("response too large")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return payload, nil
	}
	code := wireCode(payload)
	if resp.StatusCode == http.StatusUnauthorized && code == "session_closed" {
		return nil, errSessionClosed
	}
	if resp.StatusCode == http.StatusConflict && code == "attempt_not_active" {
		return nil, errAttemptNotActive
	}
	return nil, &statusError{status: resp.StatusCode, code: code}
}

func requireHTTPS(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, errOriginRejected
	}
	return parsed, nil
}

func wireCode(payload []byte) string {
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return ""
	}
	return body.Code
}

func containsID(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

func scrubURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return scrubURL(urlErr.Err)
	}
	return err
}

func safeMessage(err error) string {
	err = scrubURL(err)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg == "" {
		return "archive failed"
	}
	if len(msg) > 400 {
		return msg[:400]
	}
	return msg
}

type stopFlag struct {
	mu     sync.Mutex
	reason string
	err    error
}

func (s *stopFlag) claim(reason string, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reason != "" || s.err != nil {
		return false
	}
	s.reason = reason
	s.err = err
	return true
}

func (s *stopFlag) outcome() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

func (s *stopFlag) cause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
