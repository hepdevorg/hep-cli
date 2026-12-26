package embed_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/history/embed"
)

// reference is what Hugging Face's own code gives for a text (testdata/generate.py).
type reference struct {
	Text   string  `json:"text"`
	IDs    []int32 `json:"ids"`
	Vector string  `json:"vector"`
}

func references(t *testing.T, name string) []reference {
	t.Helper()

	body, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // G304: a file of this package.
	if err != nil {
		t.Fatal(err)
	}

	var rows []reference
	if err = sonic.Unmarshal(body, &rows); err != nil {
		t.Fatal(err)
	}

	return rows
}

func tinyShape() embed.Shape {
	return embed.Shape{Dim: 32, Layers: 2, Heads: 4, Hidden: 64, Vocabulary: 149, Tokens: 128}
}

func open(t *testing.T, weights, vocab string, shape embed.Shape) *embed.Model {
	t.Helper()

	m, err := embed.Open(weights, vocab, shape)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})

	return m
}

// compare holds the tokens to be the reference's and the vectors to be within
// a cosine of least of it.
func compare(t *testing.T, m *embed.Model, dim int, rows []reference, least float64) {
	t.Helper()

	encoder := m.NewEncoder()
	got := make([]float32, dim)

	for _, row := range rows {
		if ids := m.Tokens(row.Text); !slices.Equal(ids, row.IDs) {
			t.Errorf("tokens of %.40q = %v; want %v", row.Text, ids, row.IDs)

			continue
		}

		if err := encoder.Embed(got, row.Text); err != nil {
			t.Fatal(err)
		}

		want, err := base64.StdEncoding.DecodeString(row.Vector)
		if err != nil || len(want) != 4*dim {
			t.Fatalf("reference vector of %d bytes: %v", len(want), err)
		}

		var cosine float64
		for i, v := range got {
			cosine += float64(v) * float64(math.Float32frombits(binary.LittleEndian.Uint32(want[4*i:])))
		}

		if !(cosine >= least) {
			t.Errorf("%.40q is %.7f from its reference; want at least %.7f", row.Text, cosine, least)
		}
	}
}

// The tokens and vectors are those of transformers, in the kernel of this
// processor and in plain Go: Portuguese accents, emoji, code, ideographs, an
// empty text and texts past the model's length included.
func TestVectorsMatchTransformers(t *testing.T) {
	m := open(t, "testdata/tiny.safetensors", "testdata/tiny-vocab.txt", tinyShape())

	for name, plain := range map[string]bool{"kernel": false, "plain Go": true} {
		t.Run(name, func(t *testing.T) {
			defer embed.UsePlain(plain)()

			compare(t, m, 32, references(t, "tiny.json"), 0.999999)
		})
	}
}

// modelDir names a directory with the real model's vocab.txt and
// model.safetensors. The model has 133 MB, so this comparison is run by hand:
//
//	HEP_TEST_HISTORY_MODEL=~/.local/share/hep/history/model go test ./internal/history/embed
const modelDir = "HEP_TEST_HISTORY_MODEL"

// emulatedBy names the emulator of a comparison that did not run on the
// architecture itself. It counts, and the record says so.
const emulatedBy = "HEP_TEST_HISTORY_EMULATOR"

func TestVectorsMatchTheRealModel(t *testing.T) {
	dir := os.Getenv(modelDir) //nolint:forbidigo // the test's own switch.
	if dir == "" {
		t.Skip("set " + modelDir + " to compare with the real model")
	}

	m := open(t, filepath.Join(dir, "model.safetensors"), filepath.Join(dir, "vocab.txt"), embed.BGESmall())

	for name, plain := range map[string]bool{"kernel": false, "plain Go": true} {
		t.Run(name, func(t *testing.T) {
			defer embed.UsePlain(plain)()

			compare(t, m, 384, references(t, "bge-small.json"), leastReal)
		})
	}

	if !t.Failed() {
		record := sources(t) + " " + runtime.GOOS + "/" + runtime.GOARCH
		if emulator := os.Getenv(emulatedBy); emulator != "" { //nolint:forbidigo // the test's own switch.
			record += ", emulated by " + emulator
		}

		//nolint:gosec // G703: this package's own file.
		if err := os.WriteFile(comparedFile(runtime.GOARCH), []byte(record+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// comparedFile has the checksum of the sources that were last compared with the
// real model on an architecture: each has a kernel of its own.
func comparedFile(architecture string) string { return "testdata/compared." + architecture + ".sha256" }

// leastReal is the cosine a vector must have with the real model's.
const leastReal = 0.999999

// sources is the checksum of what computes a vector, the module that takes
// accents apart included, and of what it is compared with and how closely.
func sources(t *testing.T) string {
	t.Helper()

	files, err := filepath.Glob("*")
	if err != nil {
		t.Fatal(err)
	}

	sum := sha256.New()

	for _, name := range append(files, "testdata/bge-small.json") {
		if strings.HasSuffix(name, "_test.go") || filepath.Ext(name) == "" {
			continue
		}

		body, err := os.ReadFile(name) //nolint:gosec // G304: this package's own sources.
		if err != nil {
			t.Fatal(err)
		}

		fmt.Fprintf(sum, "%s %d\n%s", filepath.ToSlash(name), len(body), body)
	}

	module, err := os.ReadFile("../../../go.mod")
	if err != nil {
		t.Fatal(err)
	}

	text := regexp.MustCompile(`golang\.org/x/text v\S+`).Find(module)
	if text == nil {
		t.Fatal("go.mod does not name golang.org/x/text")
	}

	fmt.Fprintf(sum, "%s %v", text, leastReal)

	return hex.EncodeToString(sum.Sum(nil))
}

// A change to this package can move every vector a little and pass the tiny
// model's tests, so whoever changes it compares it with the real model: that
// writes the checksum this test looks for.
func TestComparedWithTheRealModel(t *testing.T) {
	if os.Getenv(modelDir) != "" { //nolint:forbidigo // the test's own switch.
		t.Skip("this run compares")
	}

	for _, architecture := range []string{"amd64", "arm64"} {
		compared, err := os.ReadFile(comparedFile(architecture))
		if err != nil {
			t.Fatal(err)
		}

		if sum, _, _ := strings.Cut(string(compared), " "); sum != sources(t) {
			t.Error("internal/history/embed changed since it was compared with the real model on " + architecture +
				"; do it again as docs/development.md says, and commit " + comparedFile(architecture))
		}
	}
}

// A model file that is truncated, of another shape or no model at all is an
// error, never a crash or a vector.
func TestDamagedModelFiles(t *testing.T) {
	whole, err := os.ReadFile("testdata/tiny.safetensors")
	if err != nil {
		t.Fatal(err)
	}

	header := int(binary.LittleEndian.Uint64(whole)) + 8 //nolint:gosec // G115: a small test file.
	garbled := slices.Clone(whole)
	copy(garbled[8:], "not json")

	endless := slices.Clone(whole)
	binary.LittleEndian.PutUint64(endless, math.MaxUint64-3)

	for name, body := range map[string][]byte{
		"empty": {}, "a few bytes": whole[:5], "half the header": whole[:header/2], "no weights": whole[:header],
		"the last byte missing": whole[:len(whole)-1], "a garbled header": garbled, "an endless header": endless,
	} {
		path := filepath.Join(t.TempDir(), "model")
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}

		if m, err := embed.Open(path, "testdata/tiny-vocab.txt", tinyShape()); !errors.Is(err, embed.ErrModel) {
			t.Errorf("%s: Open = %v, %v; want ErrModel", name, m, err)
		}
	}

	// Offsets whose difference is a tensor's size only because it overflows.
	var table map[string]map[string]any
	if err = sonic.Unmarshal(whole[8:header], &table); err != nil {
		t.Fatal(err)
	}

	for name, entry := range table {
		if offsets, ok := entry["data_offsets"].([]any); ok && strings.HasSuffix(name, "LayerNorm.bias") {
			//nolint:errcheck,forcetypeassert // the fixture's own header.
			begin, end := offsets[0].(float64), offsets[1].(float64)
			size := int64(end - begin)
			from := int64(math.MaxInt64 - 3)
			entry["data_offsets"] = []int64{from, from + size}
		}
	}

	names, err := sonic.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}

	// Padded, as the format has it, so that the weights are aligned.
	names = append(names, bytes.Repeat([]byte(" "), (8-len(names)%8)%8)...)
	path := filepath.Join(t.TempDir(), "model")
	body := slices.Concat(binary.LittleEndian.AppendUint64(nil, uint64(len(names))), names, whole[header:])

	//nolint:gosec // G703: the test's own temporary file.
	if err = os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	if m, err := embed.Open(path, "testdata/tiny-vocab.txt", tinyShape()); !errors.Is(err, embed.ErrModel) {
		t.Errorf("offsets that overflow: Open = %v, %v; want ErrModel", m, err)
	}

	other := tinyShape()
	other.Layers = 3

	if _, err := embed.Open(
		"testdata/tiny.safetensors",
		"testdata/tiny-vocab.txt",
		other,
	); !errors.Is(
		err,
		embed.ErrModel,
	) {
		t.Errorf("a missing layer: %v; want ErrModel", err)
	}

	other = tinyShape()
	other.Vocabulary--

	if _, err := embed.Open(
		"testdata/tiny.safetensors",
		"testdata/tiny-vocab.txt",
		other,
	); !errors.Is(
		err,
		embed.ErrModel,
	) {
		t.Errorf("another vocabulary: %v; want ErrModel", err)
	}
}

// Another program that cuts the mapped file short takes its pages away: the
// next read of them is a SIGBUS, which must end as an error, in the kernel and
// in Go.
func TestModelCutShortWhileMapped(t *testing.T) {
	whole, err := os.ReadFile("testdata/tiny.safetensors")
	if err != nil {
		t.Fatal(err)
	}

	for _, plain := range []bool{false, true} {
		restore := embed.UsePlain(plain)
		path := filepath.Join(t.TempDir(), "model")

		//nolint:gosec // G703: the test's own temporary file.
		if err := os.WriteFile(path, whole, 0o600); err != nil {
			t.Fatal(err)
		}

		m := open(t, path, "testdata/tiny-vocab.txt", tinyShape())
		encoder, vector := m.NewEncoder(), make([]float32, 32)

		if err := encoder.Embed(vector, "whole"); err != nil {
			t.Fatal(err)
		}

		// Every page but the first few of the word vectors goes.
		if err := os.Truncate(path, int64(len(whole)/3)); err != nil {
			t.Fatal(err)
		}

		if err := encoder.Embed(vector, "cut"); !errors.Is(err, embed.ErrModel) {
			t.Errorf("plain %t: Embed on a file cut short = %v; want ErrModel", plain, err)
		}

		restore()
	}
}

// cp cuts a file short and writes it again: the pages are gone at the fault and
// back when it is handled. Only where the fault is tells that it was the file.
func TestFaultIsTheFilesWhateverItsSizeIsNow(t *testing.T) {
	whole, err := os.ReadFile("testdata/tiny.safetensors")
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "model")
	//nolint:gosec // G703: the test's own temporary file.
	if err = os.WriteFile(path, whole, 0o600); err != nil {
		t.Fatal(err)
	}

	m := open(t, path, "testdata/tiny-vocab.txt", tinyShape())

	if !m.Gone(fault(m.Mapped())) {
		t.Error("a fault in the mapped file, which has all its bytes again, is not the file's")
	}

	other := new([8]byte)
	if m.Gone(fault(uintptr(unsafe.Pointer(other)))) { //nolint:gosec // G103: only its address counts.
		t.Error("a fault elsewhere is the file's")
	}
}

// fault is a runtime error with an address, as the runtime panics with.
type fault uintptr

func (f fault) Error() string { return "fault" }
func (f fault) RuntimeError() {}
func (f fault) Addr() uintptr { return uintptr(f) }
