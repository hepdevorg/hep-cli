// Package embed turns text into the vectors of BAAI/bge-small-en-v1.5 in plain
// Go: a WordPiece tokenizer and a BERT forward pass over the model's own
// safetensors file, mapped read-only so its pages belong to the file and not
// to the process.
package embed

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"unsafe"

	"github.com/bytedance/sonic"
	"golang.org/x/sys/unix"
)

// Shape is the size of a BERT encoder. Dim divided by Heads, Dim and Hidden are
// multiples of 8.
type Shape struct {
	// Dim is the length of every vector.
	Dim, Layers, Heads, Hidden, Vocabulary int
	// Tokens is the most tokens of one text the model reads.
	Tokens int
}

// BGESmall is the shape of BAAI/bge-small-en-v1.5.
func BGESmall() Shape {
	return Shape{Dim: 384, Layers: 12, Heads: 12, Hidden: 1536, Vocabulary: 30522, Tokens: 512}
}

// ErrModel is a model file that is not the one hep expects, or changed while hep read it.
var ErrModel = errors.New("the embedding model file is damaged")

// dense is a linear layer: out rows of in weights, and the bias.
type dense struct{ weight, bias []float32 }

type scaling struct{ scale, shift []float32 }

type layer struct {
	query, key, value, attention, up, down dense
	attentionNorm, outputNorm              scaling
}

// Model is the mapped model. Any number of Encoders may share it.
type Model struct {
	shape     Shape
	file      *os.File
	mapped    []byte
	vocab     vocabulary
	words     []float32
	positions []float32
	segment   []float32
	inputNorm scaling
	layers    []layer
}

// Open maps the safetensors file weights and reads the vocabulary file vocab of
// a model of this shape. A file of another size or layout is ErrModel; what its
// numbers are is the caller's to check.
func Open(weights, vocab string, shape Shape) (*Model, error) {
	words, err := readVocabulary(vocab, shape.Vocabulary)
	if err != nil {
		return nil, err
	}

	m := &Model{shape: shape, vocab: words, layers: make([]layer, shape.Layers)}
	if err = m.open(weights); err != nil {
		return nil, err
	}

	if err = m.guard(m.bind); err != nil {
		return nil, errors.Join(err, m.Close())
	}

	return m, nil
}

func (m *Model) open(path string) error {
	file, err := os.Open(path) //nolint:gosec // G304: the model file hep downloaded and checked.
	if err != nil {
		return err
	}

	info, err := file.Stat()
	if err == nil && info.Size() < 8 {
		err = ErrModel
	}

	if err == nil {
		m.mapped, err = unix.Mmap(int(file.Fd()), 0, int(info.Size()), unix.PROT_READ, unix.MAP_SHARED)
	}

	if err != nil {
		return errors.Join(err, file.Close())
	}

	m.file = file

	return nil
}

// Close unmaps the model; no Encoder may run after it.
func (m *Model) Close() error {
	mapped := m.mapped
	m.mapped = nil

	return errors.Join(unix.Munmap(mapped), m.file.Close())
}

// guard runs f, which reads the mapped file. Another program that cuts the file
// short takes its pages away, and reading them is a fault that would end hep;
// guard makes it ErrModel.
func (m *Model) guard(f func() error) (err error) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))

	defer func() {
		fault := recover()
		if fault == nil {
			return
		}

		if !m.gone(fault) {
			panic(fault)
		}

		err = ErrModel
	}()

	return f()
}

// gone reports whether a panic is a fault in the mapped file. Where the system
// does not tell the address, as an emulator, a shorter file is the sign.
func (m *Model) gone(fault any) bool {
	if at, ok := fault.(interface{ Addr() uintptr }); ok {
		start := uintptr(unsafe.Pointer(&m.mapped[0])) //nolint:gosec // G103: compared, never read through.

		return at.Addr() >= start && at.Addr()-start < uintptr(len(m.mapped))
	}

	info, err := m.file.Stat()
	_, ok := fault.(runtime.Error)

	return ok && err == nil && info.Size() < int64(len(m.mapped))
}

// File is the state of the mapped file, whatever has its name now.
func (m *Model) File() (os.FileInfo, error) { return m.file.Stat() }

type tensor struct {
	Type    string `json:"dtype"`
	Shape   []int  `json:"shape"`
	Offsets [2]int `json:"data_offsets"`
}

// binder resolves tensors by name and keeps the first failure.
type binder struct {
	tensors map[string]tensor
	data    []byte
	err     error
	// low and high bound the encoder layers' tensors, which every text reads.
	low, high int
}

func (b *binder) take(name string, shape ...int) []float32 {
	t, ok := b.tensors[name]
	size := 4

	for i, n := range shape {
		ok = ok && len(t.Shape) == len(shape) && t.Shape[i] == n
		size *= n
	}

	from, to := t.Offsets[0], t.Offsets[1]
	if !ok || t.Type != "F32" || from < 0 || from%4 != 0 || to < from || to-from != size || to > len(b.data) {
		if b.err == nil {
			b.err = fmt.Errorf("%w: tensor %s", ErrModel, name)
		}

		return nil
	}

	b.low, b.high = min(b.low, from), max(b.high, to)

	//nolint:gosec // G103: the mapped file's little-endian floats, bounds and alignment checked above.
	return unsafe.Slice((*float32)(unsafe.Pointer(&b.data[from])), size/4)
}

func (b *binder) dense(name string, in, out int) dense {
	return dense{weight: b.take(name+".weight", out, in), bias: b.take(name+".bias", out)}
}

func (b *binder) scaling(name string, dim int) scaling {
	return scaling{scale: b.take(name+".weight", dim), shift: b.take(name+".bias", dim)}
}

func (m *Model) bind() error {
	length := binary.LittleEndian.Uint64(m.mapped)
	if length > uint64(len(m.mapped)-8) || length%4 != 0 { //nolint:gosec // G115: open refuses less than 8 bytes.
		return ErrModel
	}

	header, data := m.mapped[8:8+length], m.mapped[8+length:]

	var named map[string]sonic.NoCopyRawMessage
	if err := sonic.Unmarshal(header, &named); err != nil {
		return ErrModel
	}

	b := &binder{tensors: make(map[string]tensor, len(named)), data: data}

	for name, raw := range named {
		var t tensor
		if name != "__metadata__" && sonic.Unmarshal(raw, &t) == nil {
			b.tensors[name] = t
		}
	}

	dim, hidden := m.shape.Dim, m.shape.Hidden
	m.words = b.take("embeddings.word_embeddings.weight", m.shape.Vocabulary, dim)
	m.positions = b.take("embeddings.position_embeddings.weight", m.shape.Tokens, dim)
	m.segment = b.take("embeddings.token_type_embeddings.weight", 2, dim)
	m.inputNorm = b.scaling("embeddings.LayerNorm", dim)
	b.low, b.high = len(data), 0

	for i := range m.layers {
		at := fmt.Sprintf("encoder.layer.%d.", i)
		m.layers[i] = layer{
			query:         b.dense(at+"attention.self.query", dim, dim),
			key:           b.dense(at+"attention.self.key", dim, dim),
			value:         b.dense(at+"attention.self.value", dim, dim),
			attention:     b.dense(at+"attention.output.dense", dim, dim),
			attentionNorm: b.scaling(at+"attention.output.LayerNorm", dim),
			up:            b.dense(at+"intermediate.dense", dim, hidden),
			down:          b.dense(at+"output.dense", hidden, dim),
			outputNorm:    b.scaling(at+"output.LayerNorm", dim),
		}
	}

	if b.err != nil {
		return b.err
	}

	// Ask for the layers now, in one sequential read, instead of page by page.
	page := os.Getpagesize()
	from := (8 + int(length) + b.low) / page * page //nolint:gosec // G115: length is within the file.

	return unix.Madvise(m.mapped[from:8+int(length)+b.high], unix.MADV_WILLNEED) //nolint:gosec // G115: as above.
}

// Encoder embeds one text at a time and reuses its buffers: one per goroutine.
type Encoder struct {
	model               *Model
	ids                 []int32
	x, q, k, v, context []float32
	scores, turned, up  []float32
}

// NewEncoder returns an Encoder over m.
func (m *Model) NewEncoder() *Encoder { return &Encoder{model: m} }

func grow(s []float32, n int) []float32 {
	if cap(s) < n {
		return make([]float32, n)
	}

	return s[:n]
}

func (d dense) apply(dst, src []float32, rows, in, out int) {
	mulT(dst, out, src, in, d.weight, in, rows, out, in)

	for i := range rows {
		row := dst[i*out:][:len(d.bias)]
		for j, b := range d.bias {
			row[j] += b
		}
	}
}

// Embed writes the unit vector of text to dst, which has the shape's Dim
// numbers. Of a text longer than the shape's Tokens it reads the beginning. A
// model file cut short meanwhile is ErrModel.
func (e *Encoder) Embed(dst []float32, text string) error {
	return e.model.guard(func() error {
		e.embed(dst, text)

		return nil
	})
}

func (e *Encoder) embed(dst []float32, text string) {
	m := e.model
	dim := m.shape.Dim
	e.ids = m.vocab.tokenize(e.ids[:0], text, m.shape.Tokens)
	n := len(e.ids)
	// The products run over multiples of eight tokens; the padding is masked.
	padded := (n + 7) &^ 7

	e.x = grow(e.x, padded*dim)
	e.q, e.k, e.v = grow(e.q, padded*dim), grow(e.k, padded*dim), grow(e.v, padded*dim)
	e.context, e.up = grow(e.context, padded*dim), grow(e.up, padded*m.shape.Hidden)
	e.scores, e.turned = grow(e.scores, padded*padded), grow(e.turned, padded*dim/m.shape.Heads)

	for i, id := range e.ids {
		row := e.x[i*dim:][:dim]
		word, position := m.words[int(id)*dim:][:dim], m.positions[i*dim:][:dim]

		for j := range row {
			row[j] = word[j] + position[j] + m.segment[j]
		}

		layerNorm(row, m.inputNorm.scale, m.inputNorm.shift)
	}

	for i := range m.layers {
		e.layer(&m.layers[i], n, padded)
	}

	first := e.x[:dim]

	var sum float64
	for _, v := range first {
		sum += float64(v) * float64(v)
	}

	by := float32(1 / math.Sqrt(sum))
	for i, v := range first {
		dst[i] = v * by
	}
}

func (e *Encoder) layer(l *layer, n, padded int) {
	dim, hidden := e.model.shape.Dim, e.model.shape.Hidden

	l.query.apply(e.q, e.x, n, dim, dim)
	l.key.apply(e.k, e.x, n, dim, dim)
	l.value.apply(e.v, e.x, n, dim, dim)

	for at := 0; at < dim; at += dim / e.model.shape.Heads {
		e.head(at, n, padded)
	}

	l.attention.apply(e.q, e.context, n, dim, dim)
	e.add(l.attentionNorm, n)

	l.up.apply(e.up, e.x, n, dim, hidden)
	gelu(e.up[:n*hidden])
	l.down.apply(e.q, e.up, n, hidden, dim)
	e.add(l.outputNorm, n)
}

// head writes one attention head's part of every context row, from column at.
func (e *Encoder) head(at, n, padded int) {
	dim := e.model.shape.Dim
	size := dim / e.model.shape.Heads
	scale := float32(1 / math.Sqrt(float64(size)))

	mulT(e.scores, padded, e.q[at:], dim, e.k[at:], dim, n, padded, size)

	for i := range n {
		row := e.scores[i*padded:][:padded]
		clear(row[n:])

		for j := range row[:n] {
			row[j] *= scale
		}

		softmax(row[:n])
	}

	for i := range size {
		row := e.turned[i*padded:][:padded]
		clear(row[n:])

		for j := range row[:n] {
			row[j] = e.v[j*dim+at+i]
		}
	}

	mulT(e.context[at:], dim, e.scores, padded, e.turned, padded, n, size, padded)
}

// add adds the layer's result in q to the running state and normalizes it.
func (e *Encoder) add(by scaling, n int) {
	dim := e.model.shape.Dim

	for i := range n {
		row, d := e.x[i*dim:][:dim], e.q[i*dim:][:dim]
		for j := range row {
			row[j] += d[j]
		}

		layerNorm(row, by.scale, by.shift)
	}
}

// Shape is the model's shape.
func (m *Model) Shape() Shape { return m.shape }
