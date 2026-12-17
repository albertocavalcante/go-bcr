package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"testing"
	"testing/iotest"
)

type member struct {
	name string
	kind byte
	body string
}

func archive(t testing.TB, members ...member) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		h := tar.Header{Name: m.name, Typeflag: m.kind, Size: int64(len(m.body))}
		if m.kind == tar.TypeSymlink || m.kind == tar.TypeLink {
			h.Linkname = "other"
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

const target = "release/MODULE.bazel"

var limits = Limits{CompressedBytes: 1 << 20, TarBytes: 1 << 20, FileBytes: 4096, Entries: 100}

func TestReadTarGz(t *testing.T) {
	const manifest = "# root\r\nmodule(name = \"lib\")\r\n"
	raw := archive(t, member{"./", tar.TypeDir, ""}, member{"./release/", tar.TypeDir, ""},
		member{"release/examples/MODULE.bazel", tar.TypeReg, "other"},
		member{"./" + target, tar.TypeReg, manifest}, member{"release/readme", tar.TypeReg, "after"})
	file, err := ReadTarGz(bytes.NewReader(raw), target, limits)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if string(file.Data) != manifest || file.Integrity != "sha256-"+base64.StdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("got %+v", file)
	}
}

func TestSelection(t *testing.T) {
	root := member{target, tar.TypeReg, ""}
	for _, tc := range []struct {
		name    string
		members []member
		want    string
	}{
		{"nested only", []member{{"release/examples/MODULE.bazel", tar.TypeReg, "other"}}, `release/MODULE.bazel: file does not exist`},
		{"duplicate empty", []member{root, {"./" + target, tar.TypeReg, ""}}, `duplicate archive entry "release/MODULE.bazel"`},
		{"ancestor link", []member{root, {"release", tar.TypeSymlink, ""}}, `archive parent "release" is not a directory`},
		{"ancestor file", []member{{"release", tar.TypeReg, ""}, root}, `archive parent "release" is not a directory`},
		{"hard link", []member{{target, tar.TypeLink, ""}}, `archive entry "release/MODULE.bazel" is not a regular file`},
		{"symlink", []member{{target, tar.TypeSymlink, ""}}, `archive entry "release/MODULE.bazel" is not a regular file`},
		{"directory", []member{{target + "/", tar.TypeDir, ""}}, `archive entry "release/MODULE.bazel" is not a regular file`},
		{"child", []member{root, {target + "/child", tar.TypeReg, ""}}, `archive entry "release/MODULE.bazel" has children`},
		{"case alias", []member{root, {"release/module.bazel", tar.TypeReg, ""}}, `ambiguous archive path "release/module.bazel"`},
		{"traversal", []member{root, {"x/../" + target, tar.TypeReg, ""}}, `invalid archive path "x/../release/MODULE.bazel"`},
		{"backslash", []member{root, {`release\MODULE.bazel`, tar.TypeReg, ""}}, `invalid archive path "release\\MODULE.bazel"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := ReadTarGz(bytes.NewReader(archive(t, tc.members...)), target, limits)
			if err == nil || err.Error() != tc.want || file.Data != nil || file.Integrity != "" {
				t.Fatalf("got %+v, %v, want %q", file, err, tc.want)
			}
			if tc.name == "nested only" && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		})
	}
}

func TestLimits(t *testing.T) {
	raw := archive(t, member{target, tar.TypeReg, "abc"}, member{"after", tar.TypeReg, "x"})
	exact := Limits{CompressedBytes: int64(len(raw)), TarBytes: 3072, FileBytes: 3, Entries: 2}
	if got, err := ReadTarGz(bytes.NewReader(raw), target, exact); err != nil || string(got.Data) != "abc" {
		t.Fatalf("at limit: %v, %v", got, err)
	}
	for _, tc := range []struct {
		name  string
		lower func(*Limits)
	}{
		{"compressed", func(l *Limits) { l.CompressedBytes-- }},
		{"tar", func(l *Limits) { l.TarBytes-- }},
		{"file", func(l *Limits) { l.FileBytes-- }},
		{"entries", func(l *Limits) { l.Entries-- }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := exact
			tc.lower(&l)
			got, err := ReadTarGz(bytes.NewReader(raw), target, l)
			if !errors.Is(err, ErrLimit) || got.Data != nil || got.Integrity != "" {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestBadStream(t *testing.T) {
	raw := archive(t, member{target, tar.TypeReg, "abc"})
	corrupt := bytes.Clone(raw)
	corrupt[len(raw)-8] ^= 1
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"checksum", corrupt, gzip.ErrChecksum},
		{"truncated", raw[:len(raw)-1], io.ErrUnexpectedEOF},
		{"second member", append(bytes.Clone(raw), raw...), ErrTrailingData},
		{"trailing byte", append(bytes.Clone(raw), 1), ErrTrailingData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadTarGz(bytes.NewReader(tc.data), target, limits)
			if !errors.Is(err, tc.want) || got.Data != nil || got.Integrity != "" {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}
func TestInvalidInput(t *testing.T) {
	for _, name := range []string{"", "./file", "../file", "/file", "a//b", "C:/file", "a\x1b/b", "."} {
		if _, err := ReadTarGz(bytes.NewReader(nil), name, limits); err == nil || err.Error() != fmt.Sprintf("invalid archive path %q", name) {
			t.Errorf("%q: %v", name, err)
		}
	}
	if _, err := ReadTarGz(bytes.NewReader(nil), target, Limits{}); err == nil || err.Error() != "invalid archive limits" {
		t.Fatal(err)
	}
}

func TestLateReadError(t *testing.T) {
	raw := archive(t, member{target, tar.TypeReg, "ok"})
	input := io.MultiReader(bytes.NewReader(raw), iotest.ErrReader(io.ErrClosedPipe))
	got, err := ReadTarGz(input, target, limits)
	if !errors.Is(err, io.ErrClosedPipe) || got.Data != nil || got.Integrity != "" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestTarPadding(t *testing.T) {
	raw := archive(t, member{target, tar.TypeReg, "ok"})
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		extra []byte
		want  error
	}{
		{"zeros", make([]byte, 512), nil},
		{"hidden tar", content, ErrTrailingData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			gz := gzip.NewWriter(&out)
			if _, err := gz.Write(content); err != nil {
				t.Fatal(err)
			}
			if _, err := gz.Write(tc.extra); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			got, err := ReadTarGz(&out, target, limits)
			if !errors.Is(err, tc.want) || (tc.want == nil && string(got.Data) != "ok") {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func FuzzReadTarGz(f *testing.F) {
	f.Add(archive(f, member{target, tar.TypeReg, "module(\n    name = \"rules_bz_demo\",\n    version = \"1.2.3\",\n)\n"}))
	f.Add(archive(f, member{target, tar.TypeReg, ""}, member{target, tar.TypeReg, "duplicate"}))
	f.Fuzz(func(t *testing.T, raw []byte) {
		file, err := ReadTarGz(bytes.NewReader(raw), target, limits)
		if err != nil {
			if file.Data != nil || file.Integrity != "" {
				t.Fatal("partial result on failure")
			}
			return
		}
		sum := sha256.Sum256(raw)
		if int64(len(file.Data)) > limits.FileBytes || int64(len(raw)) > limits.CompressedBytes || file.Integrity != "sha256-"+base64.StdEncoding.EncodeToString(sum[:]) {
			t.Fatal("invalid archive result")
		}
	})
}
