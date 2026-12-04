package zippack_test

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/tileforge/octoconv-worker-archive/internal/zippack"
)

func TestPack_RelativePathsRoundTrip(t *testing.T) {
	alpha := []byte("alpha-bytes")
	bravo := []byte("bravo-bytes")
	var buf bytes.Buffer
	err := zippack.Pack(&buf, []zippack.Member{
		{Name: "docs/a.txt", Body: bytes.NewReader(alpha)},
		{Name: "b.txt", Body: bytes.NewReader(bravo)},
	})
	if err != nil {
		t.Fatal(err)
	}

	got := readZip(t, buf.Bytes())
	if len(got) != 2 {
		t.Fatalf("members %d", len(got))
	}
	if !bytes.Equal(got["docs/a.txt"], alpha) || !bytes.Equal(got["b.txt"], bravo) {
		t.Fatalf("%q", got)
	}
}

func TestPack_RefusesHostileNameBeforeEntry(t *testing.T) {
	one := zippack.Member{Name: "b.txt", Body: bytes.NewReader([]byte("ok"))}
	cases := []struct {
		name    string
		members []zippack.Member
	}{
		{
			name:    "dotdot",
			members: []zippack.Member{{Name: "..", Body: bytes.NewReader([]byte("x"))}},
		},
		{
			name:    "dotdot segment",
			members: []zippack.Member{{Name: "docs/../../etc/passwd", Body: bytes.NewReader([]byte("x"))}},
		},
		{
			name:    "absolute",
			members: []zippack.Member{{Name: "/etc/passwd", Body: bytes.NewReader([]byte("x"))}},
		},
		{
			name:    "drive prefix",
			members: []zippack.Member{{Name: "C:/Windows/a.txt", Body: bytes.NewReader([]byte("x"))}},
		},
		{
			name:    "backslash",
			members: []zippack.Member{{Name: `docs\a.txt`, Body: bytes.NewReader([]byte("x"))}},
		},
		{
			name: "duplicate",
			members: []zippack.Member{
				one,
				{Name: "b.txt", Body: bytes.NewReader([]byte("other"))},
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			err := zippack.Pack(&buf, tt.members)
			if err == nil {
				t.Fatal("expected error")
			}
			if buf.Len() != 0 {
				t.Fatalf("wrote %d bytes", buf.Len())
			}
		})
	}
}

func TestPack_OpaqueUploadStaysOneMember(t *testing.T) {
	cases := []struct {
		name  string
		inner string
		body  []byte
	}{
		{name: "secret", inner: "secret.txt", body: []byte("hello")},
		{name: "dotdot inside", inner: "../x", body: []byte("nope")},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			blob := storedZip(t, tt.inner, tt.body)
			var buf bytes.Buffer
			err := zippack.Pack(&buf, []zippack.Member{
				{Name: "docs/bundle.zip", Body: bytes.NewReader(blob)},
			})
			if err != nil {
				t.Fatal(err)
			}
			outer := openZip(t, buf.Bytes())
			if len(outer.File) != 1 {
				t.Fatalf("members %d", len(outer.File))
			}
			if outer.File[0].Name != "docs/bundle.zip" {
				t.Fatalf("name %s", outer.File[0].Name)
			}
			if outer.File[0].Method != zip.Store {
				t.Fatalf("method %d", outer.File[0].Method)
			}
			member := readMember(t, outer.File[0])
			if !bytes.Equal(member, blob) {
				t.Fatal("member bytes differ from the upload")
			}
			for _, file := range outer.File {
				if file.Name == tt.inner {
					t.Fatalf("inner name %s unpacked", tt.inner)
				}
			}
			inner := openZip(t, member)
			if len(inner.File) != 1 || inner.File[0].Name != tt.inner {
				t.Fatalf("inner zip %+v", inner.File)
			}
			if !bytes.Equal(readMember(t, inner.File[0]), tt.body) {
				t.Fatal("inner bytes")
			}
		})
	}
}

func TestProductionPackDoesNotOpenAnUpload(t *testing.T) {
	raw, err := os.ReadFile("pack.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "zip.NewReader") || strings.Contains(text, "zip.OpenReader") {
		t.Fatal("production pack opens a zip")
	}
}

func readZip(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	reader := openZip(t, raw)
	got := make(map[string][]byte, len(reader.File))
	for _, file := range reader.File {
		if file.Method != zip.Store {
			t.Fatalf("%s method %d", file.Name, file.Method)
		}
		got[file.Name] = readMember(t, file)
	}
	return got
}

func openZip(t *testing.T, raw []byte) *zip.Reader {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func readMember(t *testing.T, file *zip.File) []byte {
	t.Helper()
	rc, err := file.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return body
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
