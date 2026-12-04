package zippack

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestGoModHasNoSecondZipper(t *testing.T) {
	raw, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "require" {
			if fields[1] == "github.com/klauspost/compress" || fields[1] == "github.com/alexmullins/zip" {
				t.Fatalf("require %s", line)
			}
		}
		if strings.Contains(line, "github.com/klauspost/compress") || strings.Contains(line, "github.com/alexmullins/zip") {
			t.Fatalf("go.mod requires %s", strings.TrimSpace(line))
		}
	}
}

func TestUnpack_OneFileMember(t *testing.T) {
	png := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D,
		0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x64,
		0x00, 0x00, 0x00, 0x64,
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	dir := &zip.FileHeader{Name: "docs/"}
	dir.SetMode(fs.ModeDir | 0o755)
	if _, err := zw.CreateHeader(dir); err != nil {
		t.Fatal(err)
	}
	member, err := zw.Create("docs/photo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write(png); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	names, payloads, err := Unpack(bytes.NewReader(raw), int64(len(raw)), 100<<20)
	if err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if len(names) != 1 || names[0] != "docs/photo.png" || len(payloads) != 1 || !bytes.Equal(payloads[0], png) {
		t.Fatalf("names %#v payloads %d", names, len(payloads))
	}
}

func TestUnpack_RefusesPathSymlinkBombEncryptionAndNested(t *testing.T) {
	const ceiling int64 = 100 << 20

	t.Run("hostile name", func(t *testing.T) {
		long := strings.Repeat("a", 256)
		for _, name := range []string{
			"../x",
			`a\b`,
			"/abs",
			"a//b",
			"a/../b",
			"a/./b",
			"C:/a",
			long,
			"a\x00b",
		} {
			raw := zipWithFile(t, name, []byte("x"))
			expectUnpackError(t, raw, ceiling)
		}
	})

	t.Run("hostile directory", func(t *testing.T) {
		for _, name := range []string{"/", "//", "docs//", "docs/../"} {
			raw := zipWithDirAndFile(t, name, "a.txt", []byte("a"))
			expectUnpackError(t, raw, ceiling)
		}
	})

	t.Run("directory only", func(t *testing.T) {
		expectUnpackError(t, zipWithDirectory(t, "docs/"), ceiling)
		expectUnpackError(t, zipWithDirectory(t, "photo.png/"), ceiling)
		expectUnpackError(t, zipWithDirectory(t, ""), ceiling)
	})

	t.Run("docs directory ignored", func(t *testing.T) {
		png := []byte{0x89, 0x50, 0x4E, 0x47}
		raw := zipWithDirAndFile(t, "docs/", "docs/photo.png", png)
		names, payloads, err := Unpack(bytes.NewReader(raw), int64(len(raw)), ceiling)
		if err != nil || len(names) != 1 || names[0] != "docs/photo.png" || !bytes.Equal(payloads[0], png) {
			t.Fatalf("names %#v err %v", names, err)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		expectUnpackError(t, zipWithSymlink(t, "link", false), ceiling)
		expectUnpackError(t, zipWithSymlink(t, "docs/", true), ceiling)
	})

	t.Run("ratio", func(t *testing.T) {
		expectUnpackError(t, zipWithZeros(t, 64<<10), ceiling)
	})

	t.Run("zero compressed", func(t *testing.T) {
		expectUnpackError(t, zipWithRaw(t, &zip.FileHeader{
			Name:               "a.txt",
			Method:             zip.Store,
			CRC32:              1,
			CompressedSize64:   0,
			UncompressedSize64: 10,
		}, nil), ceiling)
	})

	t.Run("encrypted", func(t *testing.T) {
		expectUnpackError(t, zipWithEncrypted(t, []byte("secret")), ceiling)
	})

	t.Run("method", func(t *testing.T) {
		body := []byte("hi")
		expectUnpackError(t, zipWithRaw(t, &zip.FileHeader{
			Name:               "a.bin",
			Method:             99,
			CRC32:              0,
			CompressedSize64:   uint64(len(body)),
			UncompressedSize64: uint64(len(body)),
		}, body), ceiling)
	})

	t.Run("count", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for i := 0; i < 33; i++ {
			w, err := zw.Create("f" + strconv.Itoa(i) + ".txt")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		expectUnpackError(t, buf.Bytes(), ceiling)
	})

	t.Run("declared sum", func(t *testing.T) {
		raw := zipWithFile(t, "a.txt", []byte("hello"))
		expectUnpackError(t, raw, 4)
	})

	t.Run("nested zip bytes", func(t *testing.T) {
		inner := zipWithFile(t, "inside.txt", []byte("in"))
		raw := zipWithFile(t, "inner.zip", inner)
		names, payloads, err := Unpack(bytes.NewReader(raw), int64(len(raw)), ceiling)
		if err != nil || len(names) != 1 || names[0] != "inner.zip" || len(payloads) != 1 || !bytes.Equal(payloads[0], inner) {
			t.Fatalf("names %#v err %v", names, err)
		}
	})

	t.Run("service file kept", func(t *testing.T) {
		body := []byte("junk")
		raw := zipWithFile(t, ".DS_Store", body)
		names, payloads, err := Unpack(bytes.NewReader(raw), int64(len(raw)), ceiling)
		if err != nil || len(names) != 1 || names[0] != ".DS_Store" || !bytes.Equal(payloads[0], body) {
			t.Fatalf("names %#v err %v", names, err)
		}
	})
}

func expectUnpackError(t *testing.T, raw []byte, maxBytes int64) {
	t.Helper()
	names, payloads, err := Unpack(bytes.NewReader(raw), int64(len(raw)), maxBytes)
	if err == nil || names != nil || payloads != nil {
		t.Fatalf("names %#v payloads %d err %v", names, len(payloads), err)
	}
}

func zipWithFile(t *testing.T, name string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipWithDirectory(t *testing.T, name string) []byte {
	t.Helper()
	if name != "" && !strings.HasSuffix(name, "/") {
		t.Fatal(name)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if name != "" {
		h := &zip.FileHeader{Name: name}
		h.SetMode(fs.ModeDir | 0o755)
		if _, err := zw.CreateHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipWithDirAndFile(t *testing.T, dirName, fileName string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: dirName}
	h.SetMode(fs.ModeDir | 0o755)
	if _, err := zw.CreateHeader(h); err != nil {
		t.Fatal(err)
	}
	w, err := zw.Create(fileName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipWithSymlink(t *testing.T, name string, withFile bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: name, Method: zip.Store}
	h.SetMode(fs.ModeSymlink | 0o777)
	w, err := zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("target")); err != nil && !strings.HasSuffix(name, "/") {
		t.Fatal(err)
	}
	if withFile {
		fw, err := zw.Create("a.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte("a")); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipWithZeros(t *testing.T, n int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("zeros.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bytes.Repeat([]byte{0}, n)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipWithEncrypted(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "secret.txt", Method: zip.Store, Flags: 1}
	w, err := zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipWithRaw(t *testing.T, h *zip.FileHeader, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateRaw(h)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) > 0 {
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
