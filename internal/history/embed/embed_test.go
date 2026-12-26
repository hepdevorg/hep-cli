package embed_test

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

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

func TestVectorsMatchTheRealModel(t *testing.T) {
	dir := os.Getenv(modelDir) //nolint:forbidigo // the test's own switch.
	if dir == "" {
		t.Skip("set " + modelDir + " to compare with the real model")
	}

	m := open(t, filepath.Join(dir, "model.safetensors"), filepath.Join(dir, "vocab.txt"), embed.BGESmall())

	for name, plain := range map[string]bool{"kernel": false, "plain Go": true} {
		t.Run(name, func(t *testing.T) {
			defer embed.UsePlain(plain)()

			compare(t, m, 384, references(t, "bge-small.json"), 0.999999)
		})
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
