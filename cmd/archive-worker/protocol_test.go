package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/tileforge/octoconv-worker-archive/internal/zippack"
)

func TestProtocolDialReadsArchiveVariables(t *testing.T) {
	dir := t.TempDir()
	cert := filepath.Join(dir, "cert.pem")
	key := filepath.Join(dir, "key.pem")
	ca := filepath.Join(dir, "ca.pem")
	manifest := filepath.Join(dir, "manifest.json")
	for _, path := range []string{cert, key, ca, manifest} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	id := uuid.New()
	t.Setenv(envProtocolCoreURL, "https://core.example")
	t.Setenv(envProtocolCert, cert)
	t.Setenv(envProtocolKey, key)
	t.Setenv(envProtocolCA, ca)
	t.Setenv(envProtocolWorkerID, id.String())
	t.Setenv(envProtocolManifest, manifest)
	t.Setenv("ARCHIVE_WORKER_CONCURRENCY", "")
	dial, err := loadProtocolDial()
	if err != nil {
		t.Fatal(err)
	}
	if !dial.ready || dial.workerID != id || dial.freeSlots != 1 || dial.core.Host != "core.example" {
		t.Fatalf("dial %+v", dial)
	}
	t.Setenv("ARCHIVE_WORKER_CONCURRENCY", "1 # one slot")
	dial, err = loadProtocolDial()
	if err != nil || dial.freeSlots != 1 {
		t.Fatalf("dial %+v %v", dial, err)
	}
}

func TestProtocolDialRejectsExtraSlots(t *testing.T) {
	dialFiles(t)
	for _, value := range []string{"2", "0", "nope"} {
		t.Setenv("ARCHIVE_WORKER_CONCURRENCY", value)
		if _, err := loadProtocolDial(); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
}

func TestProtocolDialRejectsPartialEnvironment(t *testing.T) {
	for _, key := range []string{
		envProtocolCoreURL,
		envProtocolCert,
		envProtocolKey,
		envProtocolCA,
		envProtocolWorkerID,
		envProtocolManifest,
	} {
		t.Setenv(key, "")
	}
	t.Setenv(envProtocolCoreURL, "https://core.example")
	if _, err := loadProtocolDial(); err == nil {
		t.Fatal("partial dial")
	}
}

func TestProtocolDialRejectsCleartextAndUppercaseID(t *testing.T) {
	dialFiles(t)
	id := os.Getenv(envProtocolWorkerID)
	t.Setenv(envProtocolCoreURL, "http://core.example")
	if _, err := loadProtocolDial(); err == nil {
		t.Fatal("http dial")
	}
	t.Setenv(envProtocolCoreURL, "https://core.example")
	t.Setenv(envProtocolWorkerID, strings.ToUpper(id))
	if _, err := loadProtocolDial(); err == nil {
		t.Fatal("uppercase worker id")
	}
}

func TestPack_RelativePathsRoundTrip(t *testing.T) {
	var mu sync.Mutex
	var hits []recorded
	parent := t.TempDir()
	c := protocolTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		appendHit(&mu, &hits, r, body)
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/objects/0":
				_, _ = w.Write([]byte("alpha"))
			case "/objects/1":
				_, _ = w.Write([]byte("bravo"))
			default:
				http.NotFound(w, r)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Setenv("TMPDIR", parent)
	var diskNames []string
	c.pack = func(w io.Writer, members []zippack.Member) error {
		err := filepath.WalkDir(parent, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return walkErr
			}
			diskNames = append(diskNames, d.Name())
			if d.Name() == "docs" || strings.Contains(d.Name(), "a.txt") {
				t.Errorf("client path on disk: %s", d.Name())
			}
			return nil
		})
		if err != nil {
			return err
		}
		namesOK := len(members) == 2 && members[0].Name == "docs/a.txt" && members[1].Name == "b.txt"
		if !namesOK {
			t.Fatalf("members %#v", members)
		}
		return zippack.Pack(w, members)
	}
	c.leaseSeconds = 30
	c.sessionToken = "token"
	err := c.runAssignment(
		context.Background(),
		archiveAssignment(c, "pack-ok", []string{"docs/a.txt", "b.txt"}, 2),
		controlJSON{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !containsAll(diskNames, "0", "1") {
		t.Fatalf("ordinal temps %v", diskNames)
	}
	left, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("scratch left %d", len(left))
	}
	mu.Lock()
	defer mu.Unlock()
	var puts, progress int
	for _, hit := range hits {
		if strings.Contains(string(hit.body), `"percent":100`) {
			t.Fatalf("percent 100 in %s", hit.body)
		}
		switch {
		case hit.method == http.MethodPut:
			puts++
			if hit.ctype != zipContentType {
				t.Fatalf("content type %s", hit.ctype)
			}
			got := zipMembers(t, hit.body)
			if !bytes.Equal(got["docs/a.txt"], []byte("alpha")) || !bytes.Equal(got["b.txt"], []byte("bravo")) {
				t.Fatalf("put members %q", got)
			}
			if _, ok := got["secret.txt"]; ok {
				t.Fatal("extra member")
			}
		case hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/progress"):
			progress++
			if !bytes.Contains(hit.body, []byte(`"protocol_version":2`)) {
				t.Fatalf("progress %s", hit.body)
			}
		case hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/fail"):
			t.Fatalf("fail %s", hit.body)
		}
	}
	if puts != 1 || progress != 2 {
		t.Fatalf("puts %d progress %d", puts, progress)
	}
	var saw50, saw99 bool
	for _, hit := range hits {
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/progress") {
			if bytes.Contains(hit.body, []byte(`"percent":50`)) {
				saw50 = true
			}
			if bytes.Contains(hit.body, []byte(`"percent":99`)) {
				saw99 = true
			}
		}
	}
	if !saw50 || !saw99 {
		t.Fatal("progress did not follow verified input bytes")
	}
}

func TestPack_OpaqueUploadStaysOneMember(t *testing.T) {
	blob := storedZip(t, "secret.txt", []byte("hello"))
	var mu sync.Mutex
	var hits []recorded
	c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
		"/objects/0": blob,
	}))
	parent := t.TempDir()
	t.Setenv("TMPDIR", parent)
	c.leaseSeconds = 30
	c.sessionToken = "token"
	err := c.runAssignment(
		context.Background(),
		archiveAssignment(c, "opaque", []string{"docs/bundle.zip"}, 1),
		controlJSON{},
	)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var put []byte
	for _, hit := range hits {
		if strings.Contains(string(hit.body), `"percent":100`) {
			t.Fatalf("percent 100 in %s", hit.body)
		}
		if hit.method == http.MethodPut {
			put = hit.body
		}
	}
	if put == nil {
		t.Fatal("missing put")
	}
	got := zipMembers(t, put)
	if len(got) != 1 {
		t.Fatalf("members %d", len(got))
	}
	member, ok := got["docs/bundle.zip"]
	if !ok || !bytes.Equal(member, blob) {
		t.Fatal("opaque member bytes differ")
	}
	if _, unpacked := got["secret.txt"]; unpacked {
		t.Fatal("unpacked secret.txt")
	}
	inner := zipMembers(t, member)
	if !bytes.Equal(inner["secret.txt"], []byte("hello")) {
		t.Fatal("inner zip lost")
	}
}

func storedZip(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	dst, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAssignmentOutputCapDoesNotPUT(t *testing.T) {
	var mu sync.Mutex
	var hits []recorded
	parent := t.TempDir()
	c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
		"/objects/0": []byte("alpha"),
	}))
	t.Setenv("TMPDIR", parent)
	c.leaseSeconds = 30
	c.sessionToken = "token"
	asgn := archiveAssignment(c, "too-big", []string{"a.txt"}, 1)
	asgn.Limits.MaxOutputBytes = 1
	err := c.runAssignment(context.Background(), asgn, controlJSON{})
	if err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("scratch left %d", len(left))
	}
	mu.Lock()
	defer mu.Unlock()
	sawFail := false
	for _, hit := range hits {
		if hit.method == http.MethodPut {
			t.Fatal("put over the assignment cap")
		}
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/fail") {
			sawFail = true
			if !bytes.Contains(hit.body, []byte("output too large")) {
				t.Fatalf("fail %s", hit.body)
			}
		}
	}
	if !sawFail {
		t.Fatal("missing fail")
	}
}

func TestAssignmentPackErrorDoesNotPUT(t *testing.T) {
	var mu sync.Mutex
	var hits []recorded
	parent := t.TempDir()
	c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
		"/objects/0": []byte("alpha"),
		"/objects/1": []byte("bravo"),
	}))
	t.Setenv("TMPDIR", parent)
	c.pack = func(io.Writer, []zippack.Member) error {
		return errors.New("zippack: pack failed")
	}
	c.leaseSeconds = 30
	c.sessionToken = "token"
	err := c.runAssignment(
		context.Background(),
		archiveAssignment(c, "pack-bad", []string{"docs/a.txt", "b.txt"}, 2),
		controlJSON{},
	)
	if err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("scratch left %d", len(left))
	}
	mu.Lock()
	defer mu.Unlock()
	sawFail := false
	for _, hit := range hits {
		if hit.method == http.MethodPut {
			t.Fatal("put after pack error")
		}
		if strings.Contains(string(hit.body), `"percent":100`) {
			t.Fatalf("percent 100 in %s", hit.body)
		}
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/fail") {
			sawFail = true
			badCode := !bytes.Contains(hit.body, []byte(`"engine_code":"engine_error"`))
			badText := !bytes.Contains(hit.body, []byte("pack failed"))
			if badCode || badText {
				t.Fatalf("fail %s", hit.body)
			}
		}
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/complete") {
			t.Fatal("complete after pack error")
		}
	}
	if !sawFail {
		t.Fatal("missing fail")
	}
}

func TestPack_RefusesHostileNameBeforeEntry(t *testing.T) {
	cases := []struct {
		name  string
		paths []string
		files int
	}{
		{name: "dotdot", paths: []string{"../x"}, files: 1},
		{name: "duplicate", paths: []string{"b.txt", "b.txt"}, files: 2},
		{name: "backslash", paths: []string{`docs\a.txt`}, files: 1},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var hits []recorded
			parent := t.TempDir()
			bodies := map[string][]byte{}
			for i := 0; i < tt.files; i++ {
				bodies["/objects/"+strconv.Itoa(i)] = []byte("x")
			}
			c := protocolTestClient(t, recordHandler(t, &mu, &hits, bodies))
			t.Setenv("TMPDIR", parent)
			c.leaseSeconds = 30
			c.sessionToken = "token"
			err := c.runAssignment(
				context.Background(),
				archiveAssignment(c, "hostile-"+tt.name, tt.paths, tt.files),
				controlJSON{},
			)
			if err != nil {
				t.Fatal(err)
			}
			left, err := os.ReadDir(parent)
			if err != nil {
				t.Fatal(err)
			}
			if len(left) != 0 {
				t.Fatalf("scratch left %d", len(left))
			}
			mu.Lock()
			defer mu.Unlock()
			sawFail := false
			for _, hit := range hits {
				if hit.method == http.MethodPut || hit.method == http.MethodGet {
					t.Fatalf("transfer %s %s", hit.method, hit.path)
				}
				if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/fail") {
					sawFail = true
				}
			}
			if !sawFail {
				t.Fatal("missing fail")
			}
		})
	}
}

func TestProtocol_ErrorAndCancelDoNotPut(t *testing.T) {
	t.Run("close", func(t *testing.T) {
		var mu sync.Mutex
		var hits []recorded
		parent := t.TempDir()
		c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
			"/objects/0": []byte("alpha"),
		}))
		t.Setenv("TMPDIR", parent)
		sawOrdinal := false
		sawZip := false
		c.pack = func(w io.Writer, members []zippack.Member) error {
			err := filepath.WalkDir(parent, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				switch d.Name() {
				case "0":
					sawOrdinal = true
				case "packed":
					sawZip = true
				}
				return nil
			})
			if err != nil {
				return err
			}
			if packErr := zippack.Pack(w, members); packErr != nil {
				return packErr
			}
			return errors.New("zippack: close")
		}
		c.leaseSeconds = 30
		c.sessionToken = "token"
		err := c.runAssignment(
			context.Background(),
			archiveAssignment(c, "close-fail", []string{"a.txt"}, 1),
			controlJSON{},
		)
		if err != nil {
			t.Fatal(err)
		}
		if !sawOrdinal || !sawZip {
			t.Fatalf("during close ordinal=%v zip=%v", sawOrdinal, sawZip)
		}
		assertNoStoredArchive(t, parent, &mu, &hits)
	})

	t.Run("cancel", func(t *testing.T) {
		var mu sync.Mutex
		var hits []recorded
		parent := t.TempDir()
		c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
			"/objects/0": []byte("alpha"),
		}))
		t.Setenv("TMPDIR", parent)
		ctx, cancel := context.WithCancel(context.Background())
		sawOrdinal := false
		sawZip := false
		c.pack = func(w io.Writer, members []zippack.Member) error {
			err := filepath.WalkDir(parent, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				switch d.Name() {
				case "0":
					sawOrdinal = true
				case "packed":
					sawZip = true
				}
				return nil
			})
			if err != nil {
				return err
			}
			cancel()
			return zippack.Pack(w, members)
		}
		c.leaseSeconds = 30
		c.sessionToken = "token"
		err := c.runAssignment(
			ctx,
			archiveAssignment(c, "cancel-pack", []string{"a.txt"}, 1),
			controlJSON{},
		)
		if err != nil {
			t.Fatal(err)
		}
		if !sawOrdinal || !sawZip {
			t.Fatalf("during cancel ordinal=%v zip=%v", sawOrdinal, sawZip)
		}
		assertNoStoredArchive(t, parent, &mu, &hits)
	})
}

func TestProtocol_ScratchBudgetCoversInputs(t *testing.T) {
	t.Run("over budget", func(t *testing.T) {
		var mu sync.Mutex
		var hits []recorded
		parent := t.TempDir()
		c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
			"/objects/0": bytes.Repeat([]byte("x"), 8),
		}))
		t.Setenv("TMPDIR", parent)
		c.leaseSeconds = 30
		c.sessionToken = "token"
		asgn := archiveAssignment(c, "scratch-over", []string{"a.txt"}, 1)
		asgn.Limits.MaxOutputBytes = (100 << 20) + (1 << 20)
		size := int64((100 << 20) + (1 << 19))
		asgn.Inputs[0].SizeBytes = &size
		err := c.runAssignment(context.Background(), asgn, controlJSON{})
		if err != nil {
			t.Fatal(err)
		}
		left, err := os.ReadDir(parent)
		if err != nil {
			t.Fatal(err)
		}
		if len(left) != 0 {
			t.Fatalf("scratch left %d", len(left))
		}
		mu.Lock()
		defer mu.Unlock()
		sawFail := false
		for _, hit := range hits {
			if hit.method == http.MethodGet || hit.method == http.MethodPut {
				t.Fatalf("transfer %s %s", hit.method, hit.path)
			}
			if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/complete") {
				t.Fatal("complete")
			}
			if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/fail") {
				sawFail = true
				if !bytes.Contains(hit.body, []byte("scratch budget")) {
					t.Fatalf("fail %s", hit.body)
				}
			}
		}
		if !sawFail {
			t.Fatal("missing fail")
		}
	})

	t.Run("within budget", func(t *testing.T) {
		var mu sync.Mutex
		var hits []recorded
		c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
			"/objects/0": []byte("alpha"),
		}))
		parent := t.TempDir()
		t.Setenv("TMPDIR", parent)
		c.leaseSeconds = 30
		c.sessionToken = "token"
		asgn := archiveAssignment(c, "scratch-ok", []string{"a.txt"}, 1)
		size := int64(len("alpha"))
		asgn.Inputs[0].SizeBytes = &size
		err := c.runAssignment(context.Background(), asgn, controlJSON{})
		if err != nil {
			t.Fatal(err)
		}
		left, err := os.ReadDir(parent)
		if err != nil {
			t.Fatal(err)
		}
		if len(left) != 0 {
			t.Fatalf("scratch left %d", len(left))
		}
		mu.Lock()
		defer mu.Unlock()
		var gets, puts int
		for _, hit := range hits {
			switch hit.method {
			case http.MethodGet:
				gets++
			case http.MethodPut:
				puts++
			}
		}
		if gets != 1 || puts != 1 {
			t.Fatalf("gets %d puts %d", gets, puts)
		}
	})

	t.Run("error", func(t *testing.T) {
		var mu sync.Mutex
		var hits []recorded
		parent := t.TempDir()
		c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
			"/objects/0": []byte("alpha"),
			"/objects/1": []byte("bravo"),
		}))
		t.Setenv("TMPDIR", parent)
		saw := map[string]bool{}
		c.pack = func(w io.Writer, members []zippack.Member) error {
			err := filepath.WalkDir(parent, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				saw[d.Name()] = true
				return nil
			})
			if err != nil {
				return err
			}
			if packErr := zippack.Pack(w, members); packErr != nil {
				return packErr
			}
			return errors.New("zippack: close")
		}
		c.leaseSeconds = 30
		c.sessionToken = "token"
		err := c.runAssignment(
			context.Background(),
			archiveAssignment(c, "scratch-close", []string{"a.txt", "b.txt"}, 2),
			controlJSON{},
		)
		if err != nil {
			t.Fatal(err)
		}
		if !saw["0"] || !saw["1"] || !saw["packed"] {
			t.Fatalf("during close saw %v", saw)
		}
		assertNoStoredArchive(t, parent, &mu, &hits)
	})

	t.Run("cancel", func(t *testing.T) {
		var mu sync.Mutex
		var hits []recorded
		parent := t.TempDir()
		c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
			"/objects/0": []byte("alpha"),
			"/objects/1": []byte("bravo"),
		}))
		t.Setenv("TMPDIR", parent)
		ctx, cancel := context.WithCancel(context.Background())
		saw := map[string]bool{}
		c.pack = func(w io.Writer, members []zippack.Member) error {
			err := filepath.WalkDir(parent, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				saw[d.Name()] = true
				return nil
			})
			if err != nil {
				return err
			}
			cancel()
			return zippack.Pack(w, members)
		}
		c.leaseSeconds = 30
		c.sessionToken = "token"
		err := c.runAssignment(
			ctx,
			archiveAssignment(c, "scratch-cancel", []string{"a.txt", "b.txt"}, 2),
			controlJSON{},
		)
		if err != nil {
			t.Fatal(err)
		}
		if !saw["0"] || !saw["1"] || !saw["packed"] {
			t.Fatalf("during cancel saw %v", saw)
		}
		assertNoStoredArchive(t, parent, &mu, &hits)
	})

	t.Run("deadline", func(t *testing.T) {
		var mu sync.Mutex
		var hits []recorded
		parent := t.TempDir()
		c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
			"/objects/0": []byte("alpha"),
		}))
		t.Setenv("TMPDIR", parent)
		saw := map[string]bool{}
		c.pack = func(w io.Writer, members []zippack.Member) error {
			err := filepath.WalkDir(parent, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return walkErr
				}
				saw[d.Name()] = true
				return nil
			})
			if err != nil {
				return err
			}
			time.Sleep(1500 * time.Millisecond)
			return zippack.Pack(w, members)
		}
		c.leaseSeconds = 30
		c.sessionToken = "token"
		asgn := archiveAssignment(c, "scratch-deadline", []string{"a.txt"}, 1)
		asgn.AttemptDeadline = time.Now().Add(time.Second).Format(time.RFC3339Nano)
		err := c.runAssignment(context.Background(), asgn, controlJSON{})
		if err != nil {
			t.Fatal(err)
		}
		if !saw["0"] || !saw["packed"] {
			t.Fatalf("during deadline saw %v", saw)
		}
		assertNoStoredArchive(t, parent, &mu, &hits)
		mu.Lock()
		defer mu.Unlock()
		sawTimeout := false
		for _, hit := range hits {
			if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/fail") &&
				bytes.Contains(hit.body, []byte(`"engine_code":"timeout"`)) {
				sawTimeout = true
			}
		}
		if !sawTimeout {
			t.Fatal("missing timeout")
		}
	})
}

func assertNoStoredArchive(t *testing.T, parent string, mu *sync.Mutex, hits *[]recorded) {
	t.Helper()
	left, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("scratch left %d", len(left))
	}
	mu.Lock()
	defer mu.Unlock()
	for _, hit := range *hits {
		if hit.method == http.MethodPut {
			t.Fatal("put")
		}
		if strings.Contains(string(hit.body), `"percent":100`) {
			t.Fatalf("percent 100 in %s", hit.body)
		}
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/complete") {
			t.Fatal("complete")
		}
	}
}

func TestPostProgressRejects100AndSkips429(t *testing.T) {
	var calls int
	c := protocolTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	c.sessionToken = "token"
	asgn := assignmentJSON{AttemptID: "a", AttemptToken: "t"}
	hundred := 100
	if err := c.postProgress(context.Background(), asgn, &hundred); err == nil {
		t.Fatal("accepted 100")
	}
	if calls != 0 {
		t.Fatal("posted 100")
	}
	zero := 0
	if err := c.postProgress(context.Background(), asgn, &zero); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("calls %d", calls)
	}
}

func TestProductionProtocolDoesNotOpenAnUpload(t *testing.T) {
	raw, err := os.ReadFile("protocol.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	opensZip := strings.Contains(text, "zip.NewReader") || strings.Contains(text, "zip.OpenReader")
	if opensZip || strings.Contains(text, "PANDOC_") {
		t.Fatal("protocol opens an upload or reads pandoc env")
	}
	mod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	modText := string(mod)
	if !strings.Contains(modText, "github.com/google/uuid v1.6.0") {
		t.Fatalf("go.mod %s", modText)
	}
	if strings.Contains(modText, "golang.org/x/sys") || strings.Contains(modText, "klauspost") {
		t.Fatalf("go.mod %s", modText)
	}
}

type recorded struct {
	method string
	path   string
	body   []byte
	ctype  string
}

func protocolTestClient(t *testing.T, handler http.Handler) *protocolClient {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	core, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	httpClient := srv.Client()
	return &protocolClient{
		core:     core,
		coreHTTP: httpClient,
		fileHTTP: httpClient,
		term:     make(chan struct{}),
	}
}

func recordHandler(t *testing.T, mu *sync.Mutex, hits *[]recorded, gets map[string][]byte) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		appendHit(mu, hits, r, body)
		if r.Method == http.MethodGet {
			payload, ok := gets[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(payload)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func archiveAssignment(c *protocolClient, id string, paths []string, inputs int) assignmentJSON {
	base := c.core.String() + "/objects/"
	in := make([]fileLinkJSON, inputs)
	for i := 0; i < inputs; i++ {
		in[i] = fileLinkJSON{
			Role:    "source",
			Ordinal: i,
			Href:    base + strconv.Itoa(i),
			Format:  "files",
		}
	}
	raw := []byte(`{"paths":[]}`)
	if paths != nil {
		var buf bytes.Buffer
		buf.WriteString(`{"paths":[`)
		for i, path := range paths {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(strconv.Quote(path))
		}
		buf.WriteString(`]}`)
		raw = buf.Bytes()
	}
	return assignmentJSON{
		AttemptID:       id,
		AttemptToken:    "attempt-token",
		AttemptDeadline: time.Now().Add(30 * time.Minute).Format(time.RFC3339Nano),
		LeaseExpiresAt:  time.Now().Add(time.Hour).Format(time.RFC3339Nano),
		Limits:          limitsJSON{MaxOutputBytes: 100 << 20},
		Inputs:          in,
		Outputs: []fileLinkJSON{{
			Role:    "primary",
			Ordinal: 0,
			Href:    base + "out",
			Format:  "zip",
		}},
		Parameters: raw,
	}
}

func dialFiles(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	cert := filepath.Join(dir, "cert.pem")
	key := filepath.Join(dir, "key.pem")
	ca := filepath.Join(dir, "ca.pem")
	manifest := filepath.Join(dir, "manifest.json")
	for _, path := range []string{cert, key, ca, manifest} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(envProtocolCoreURL, "https://core.example")
	t.Setenv(envProtocolCert, cert)
	t.Setenv(envProtocolKey, key)
	t.Setenv(envProtocolCA, ca)
	t.Setenv(envProtocolWorkerID, uuid.New().String())
	t.Setenv(envProtocolManifest, manifest)
	t.Setenv("ARCHIVE_WORKER_CONCURRENCY", "")
}

func appendHit(mu *sync.Mutex, hits *[]recorded, r *http.Request, body []byte) {
	mu.Lock()
	defer mu.Unlock()
	*hits = append(*hits, recorded{
		method: r.Method,
		path:   r.URL.Path,
		body:   append([]byte(nil), body...),
		ctype:  r.Header.Get("Content-Type"),
	})
}

func containsAll(got []string, want ...string) bool {
	have := map[string]bool{}
	for _, name := range got {
		have[name] = true
	}
	for _, name := range want {
		if !have[name] {
			return false
		}
	}
	return true
}

func zipMembers(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string][]byte, len(reader.File))
	for _, file := range reader.File {
		rc, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(rc)
		closeErr := rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
		got[file.Name] = body
	}
	return got
}

func TestProtocol_ExtractionUnpacksBeforePaths(t *testing.T) {
	png := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D,
		0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x64,
		0x00, 0x00, 0x00, 0x64,
	}
	blob := extractionMemberZip(t, "docs/photo.png", png)
	var mu sync.Mutex
	var hits []recorded
	c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
		"/objects/0": blob,
	}))
	t.Setenv("TMPDIR", t.TempDir())
	c.leaseSeconds = 30
	c.sessionToken = "token"
	asgn := archiveAssignment(c, "extract", nil, 1)
	asgn.Inputs[0].Format = "zip"
	asgn.Parameters = []byte(imageUnpack)
	asgn.Outputs = []fileLinkJSON{{
		Role:    "primary",
		Ordinal: 0,
		Href:    c.core.String() + "/objects/out",
		Format:  "png",
	}}
	if err := c.runAssignment(context.Background(), asgn, controlJSON{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	var put []byte
	var complete []byte
	for _, hit := range hits {
		if strings.Contains(string(hit.body), `"percent":100`) {
			t.Fatalf("percent 100 in %s", hit.body)
		}
		if hit.method == http.MethodPut && strings.HasSuffix(hit.path, "/out") {
			put = hit.body
		}
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/complete") {
			complete = hit.body
		}
	}
	mu.Unlock()
	if !bytes.Equal(put, png) {
		t.Fatalf("put %d bytes", len(put))
	}
	var done completeJSON
	if err := json.Unmarshal(complete, &done); err != nil {
		t.Fatalf("complete: %v body=%s", err, complete)
	}
	if len(done.Artifacts) != 1 {
		t.Fatalf("artifacts %d", len(done.Artifacts))
	}
	art := done.Artifacts[0]
	if art.Role != "primary" || art.Ordinal != 0 || art.Format != "png" || art.ContentType != "image/png" {
		t.Fatalf("artifact %+v", art)
	}
	if art.ContentType == zipContentType {
		t.Fatal("artifactFor content type")
	}

	packed := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
		"/objects/0": []byte("alpha"),
	}))
	hits = nil
	t.Setenv("TMPDIR", t.TempDir())
	packed.leaseSeconds = 30
	packed.sessionToken = "token"
	if err := packed.runAssignment(context.Background(), archiveAssignment(packed, "pack", []string{"docs/a.txt"}, 1), controlJSON{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var zipPut []byte
	for _, hit := range hits {
		if hit.method == http.MethodPut {
			zipPut = hit.body
		}
	}
	if zipPut == nil {
		t.Fatal("missing pack put")
	}
	members := zipMembers(t, zipPut)
	if !bytes.Equal(members["docs/a.txt"], []byte("alpha")) {
		t.Fatalf("packed %#v", members)
	}
}

func TestProtocol_ExtractionDocxContentType(t *testing.T) {
	blob := extractionMemberZip(t, "docs/report.docx", []byte("docx-bytes"))
	var mu sync.Mutex
	var hits []recorded
	c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
		"/objects/0": blob,
	}))
	t.Setenv("TMPDIR", t.TempDir())
	c.leaseSeconds = 30
	c.sessionToken = "token"
	asgn := archiveAssignment(c, "extract", nil, 1)
	asgn.Inputs[0].Format = "zip"
	asgn.Parameters = []byte(`{"archive_extraction":{
		"phase":"unpack","pair_capability_id":"octoconv.convert.document","pair_capability_version":1,
		"pair_engine":"document","source":"docx","target":"pdf","operation":"convert",
		"opts":{},"entries":[{"name":"docs/report.docx"}],"next":0}}`)
	asgn.Outputs = []fileLinkJSON{{
		Role:    "primary",
		Ordinal: 0,
		Href:    c.core.String() + "/objects/out",
		Format:  "docx",
	}}
	if err := c.runAssignment(context.Background(), asgn, controlJSON{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var complete []byte
	for _, hit := range hits {
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/complete") {
			complete = hit.body
		}
	}
	var done completeJSON
	if err := json.Unmarshal(complete, &done); err != nil {
		t.Fatalf("complete: %v body=%s", err, complete)
	}
	if len(done.Artifacts) != 1 {
		t.Fatalf("artifacts %d", len(done.Artifacts))
	}
	art := done.Artifacts[0]
	const docxMIME = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	if art.Role != "primary" || art.Ordinal != 0 || art.Format != "docx" || art.ContentType != docxMIME {
		t.Fatalf("artifact %+v", art)
	}
	if art.ContentType == "application/octet-stream" || art.ContentType == "application/zip" {
		t.Fatalf("content type %s", art.ContentType)
	}
}

func TestMemberContentType_CatalogSources(t *testing.T) {
	const (
		docx  = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		xlsx  = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
		pptx  = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
		octet = "application/octet-stream"
	)
	cases := []struct {
		format string
		want   string
	}{
		{"docx", docx},
		{"pdf", "application/pdf"},
		{"heic", "image/heic"},
		{"tiff", "image/tiff"},
		{"tif", "image/tiff"},
		{"png", "image/png"},
		{"jpg", "image/jpeg"},
		{"jpeg", "image/jpeg"},
		{"webp", "image/webp"},
		{"xlsx", xlsx},
		{"pptx", pptx},
		{"odt", "application/vnd.oasis.opendocument.text"},
		{"ods", "application/vnd.oasis.opendocument.spreadsheet"},
		{"odp", "application/vnd.oasis.opendocument.presentation"},
		{"html", "text/html"},
		{"htm", "text/html"},
		{"md", "text/markdown"},
		{"rst", "text/x-rst"},
		{"org", "text/plain"},
		{"latex", "application/x-latex"},
		{"tex", "application/x-latex"},
		{"epub", "application/epub+zip"},
		{"step", "model/step"},
		{"stp", "model/step"},
		{"iges", "model/iges"},
		{"igs", "model/iges"},
		{"stl", "model/stl"},
		{"mp3", "audio/mpeg"},
		{"wav", "audio/wav"},
		{"m4a", "audio/mp4"},
		{"ogg", "audio/ogg"},
		{"mp4", "video/mp4"},
		{"mov", "video/quicktime"},
		{"avi", "video/x-msvideo"},
		{"mkv", "video/x-matroska"},
		{"webm", "video/webm"},
		{"docm", octet},
		{"xlsm", octet},
		{"pptm", octet},
		{"dxf", octet},
		{"dwg", octet},
		{"DOCX", docx},
		{".docx", docx},
		{"gif", "image/gif"},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			if got := memberContentType(tc.format); got != tc.want {
				t.Fatalf("memberContentType(%q) = %q, want %q", tc.format, got, tc.want)
			}
		})
	}
}

func extractionMemberZip(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	dir := &zip.FileHeader{Name: "docs/"}
	dir.SetMode(fs.ModeDir | 0o755)
	if _, err := zw.CreateHeader(dir); err != nil {
		t.Fatal(err)
	}
	member, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProtocol_ExtractionFailDoesNotPut(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	member, err := zw.Create("../x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write([]byte("nope")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var hits []recorded
	parent := t.TempDir()
	c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
		"/objects/0": buf.Bytes(),
	}))
	t.Setenv("TMPDIR", parent)
	c.leaseSeconds = 30
	c.sessionToken = "token"
	asgn := archiveAssignment(c, "hostile", nil, 1)
	asgn.Inputs[0].Format = "zip"
	asgn.Parameters = []byte(imageUnpack)
	asgn.Outputs = []fileLinkJSON{{
		Role:    "primary",
		Ordinal: 0,
		Href:    c.core.String() + "/objects/out",
		Format:  "png",
	}}
	if err := c.runAssignment(context.Background(), asgn, controlJSON{}); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("scratch left %d", len(left))
	}
	mu.Lock()
	defer mu.Unlock()
	sawFail := false
	for _, hit := range hits {
		if hit.method == http.MethodPut {
			t.Fatal("put")
		}
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/complete") {
			t.Fatal("complete")
		}
		if hit.method == http.MethodPost && strings.HasSuffix(hit.path, "/fail") {
			sawFail = true
		}
	}
	if !sawFail {
		t.Fatal("missing fail")
	}
}

func TestProtocol_ExtractionOperations(t *testing.T) {
	for _, tc := range []struct {
		name, source, member, contentType, params string
	}{
		{"render", "step", "docs/part.step", "model/step", `{"archive_extraction":{
			"phase":"unpack","pair_capability_id":"octoconv.render.cad","pair_capability_version":3,
			"pair_engine":"cad","source":"step","target":"png","operation":"render",
			"opts":{"body_surfaces":[{"body":0,"material":"steel"}]},"entries":[{"name":"docs/part.step"}],"next":0}}`},
		{"sanitize", "png", "docs/photo.png", "image/png", `{"archive_extraction":{
			"phase":"unpack","pair_capability_id":"octoconv.sanitize.probe","pair_capability_version":1,
			"pair_engine":"probe","source":"png","target":"png","operation":"sanitize",
			"opts":{},"entries":[{"name":"docs/photo.png"}],"next":0}}`},
		{"storyboard", "mp4", "docs/movie.mp4", "video/mp4", `{"archive_extraction":{
			"phase":"unpack","pair_capability_id":"octoconv.storyboard.av","pair_capability_version":1,
			"pair_engine":"av","source":"mp4","target":"webp","operation":"storyboard",
			"opts":{"selection":"auto","timestamps":false},"entries":[{"name":"docs/movie.mp4"}],"next":0}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var hits []recorded
			c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
				"/objects/0": extractionMemberZip(t, tc.member, []byte("original")),
			}))
			asgn := archiveAssignment(c, tc.name, nil, 1)
			asgn.Inputs[0].Format = "zip"
			asgn.Outputs[0].Format = tc.source
			asgn.Parameters = []byte(tc.params)
			if err := c.runAssignment(t.Context(), asgn, controlJSON{}); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(hits) < 3 || !strings.HasSuffix(hits[len(hits)-1].path, "/complete") {
				t.Fatalf("missing completion: %+v", hits)
			}
			if put := hits[len(hits)-2]; put.method != http.MethodPut || put.ctype != tc.contentType || string(put.body) != "original" {
				t.Fatalf("unexpected upload: %+v", put)
			}
		})
	}
}

func TestProtocol_ExtractionMismatchedMember(t *testing.T) {
	var mu sync.Mutex
	var hits []recorded
	c := protocolTestClient(t, recordHandler(t, &mu, &hits, map[string][]byte{
		"/objects/0": extractionMemberZip(t, "docs/other.png", []byte("unexpected")),
	}))
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	asgn := archiveAssignment(c, "mismatch", nil, 1)
	asgn.Inputs[0].Format = "zip"
	asgn.Outputs[0].Format = "png"
	asgn.Parameters = []byte(imageUnpack)
	if err := c.runAssignment(t.Context(), asgn, controlJSON{}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 2 || hits[0].method != http.MethodGet || hits[1].path != "/worker/v1/attempts/mismatch/fail" {
		t.Fatalf("expected only GET and failure report, got %+v", hits)
	}
	var fail failJSON
	if err := json.Unmarshal(hits[1].body, &fail); err != nil || fail.EngineCode != "engine_error" || fail.Message != "archive members do not match assignment" {
		t.Fatalf("unexpected failure: %+v, %v", fail, err)
	}
}
