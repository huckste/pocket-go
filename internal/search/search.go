// Package search ranks transcripts by their best matching excerpt.
package search

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Document contains a recording ID and its transcript.
type Document struct {
	ID, Text string
}

// Hit is the best matching excerpt for a recording, with cosine similarity in [-1, 1].
type Hit struct {
	ID, Excerpt string
	Score       float64
}

// Embed computes one vector per input, in the same order.
type Embed func(ctx context.Context, texts []string) ([][]float64, error)

const (
	chunkWords   = 300
	chunkOverlap = 50 // Keep phrases that span a chunk boundary.
)

// Index caches embeddings for one model and is safe for concurrent use.
type Index struct {
	cacheDir string
	model    string
	embed    Embed

	mu  sync.Mutex
	mem map[string][]float64
}

// New creates an index. An empty cacheDir keeps its cache in memory only.
func New(cacheDir, model string, embed Embed) *Index {
	return &Index{
		cacheDir: cacheDir,
		model:    model,
		embed:    embed,
		mem:      make(map[string][]float64),
	}
}

// Search returns up to limit hits, one per recording. Ties are ordered by ID.
func (ix *Index) Search(ctx context.Context, query string, docs []Document, limit int) ([]Hit, error) {
	if ix == nil || ix.embed == nil {
		return nil, errors.New("search: no embed function")
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, errors.New("search: empty query")
	}
	if limit <= 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, nil
	}

	docPrefix, queryPrefix := prefixesFor(ix.model)

	type chunk struct{ id, text, fingerprint string }
	var chunks []chunk
	var misses []string
	inputs := []string{queryPrefix + query}
	seenFP := make(map[string]bool)
	for _, doc := range docs {
		for _, text := range chunkWordsOf(doc.Text) {
			fp := fingerprint(ix.model, text)
			chunks = append(chunks, chunk{id: doc.ID, text: text, fingerprint: fp})
			if seenFP[fp] {
				continue
			}
			seenFP[fp] = true
			if _, ok := ix.lookup(fp); !ok {
				misses = append(misses, fp)
				inputs = append(inputs, docPrefix+text)
			}
		}
	}

	vecs, err := ix.embed(ctx, inputs)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	if err := validateVectors(vecs, len(inputs)); err != nil {
		return nil, err
	}
	queryVec := vecs[0]
	for i, fp := range misses {
		ix.remember(fp, vecs[1+i])
		ix.writeDisk(fp, vecs[1+i])
	}

	cands := make([]Hit, 0, len(docs))
	for _, part := range chunks {
		v, _ := ix.memGet(part.fingerprint)
		if len(v) != len(queryVec) {
			// A model tag can be updated after its chunks were cached.
			fresh, err := ix.embed(ctx, []string{docPrefix + part.text})
			if err != nil {
				return nil, fmt.Errorf("refresh cached embedding: %w", err)
			}
			if err := validateVectors(fresh, 1); err != nil {
				return nil, err
			}
			v = fresh[0]
			if len(v) != len(queryVec) {
				return nil, errors.New("query and document embedding dimensions differ")
			}
			ix.remember(part.fingerprint, v)
			ix.writeDisk(part.fingerprint, v)
		}
		cands = append(cands, Hit{ID: part.id, Excerpt: part.text, Score: cosine(queryVec, v)})
	}
	sort.SliceStable(cands, func(a, b int) bool {
		if cands[a].Score != cands[b].Score {
			return cands[a].Score > cands[b].Score
		}
		return cands[a].ID < cands[b].ID
	})

	out := make([]Hit, 0, min(limit, len(cands)))
	seenID := make(map[string]bool, len(docs))
	for _, h := range cands {
		if seenID[h.ID] {
			continue
		}
		seenID[h.ID] = true
		out = append(out, h)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// Nomic uses different task prefixes for queries and indexed text.
func prefixesFor(model string) (docPrefix, queryPrefix string) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "nomic-embed-text") {
		return "search_document: ", "search_query: "
	}
	return "", ""
}

func chunkWordsOf(text string) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	if len(words) <= chunkWords {
		return []string{strings.Join(words, " ")}
	}
	stride := chunkWords - chunkOverlap
	var out []string
	for start := 0; start < len(words); start += stride {
		end := min(start+chunkWords, len(words))
		out = append(out, strings.Join(words[start:end], " "))
		if end == len(words) {
			break
		}
	}
	return out
}

func fingerprint(model, text string) string {
	h := sha256.New()
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write([]byte(text))
	return hex.EncodeToString(h.Sum(nil))
}

func validateVectors(vecs [][]float64, want int) error {
	if len(vecs) != want {
		return fmt.Errorf("embed returned %d vectors for %d texts", len(vecs), want)
	}
	dim := -1
	for i, v := range vecs {
		if len(v) == 0 {
			return fmt.Errorf("embedding %d is empty", i)
		}
		if dim < 0 {
			dim = len(v)
		} else if len(v) != dim {
			return fmt.Errorf("embedding %d has %d dimensions, want %d", i, len(v), dim)
		}
		for _, x := range v {
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return fmt.Errorf("embedding %d contains a NaN or Inf", i)
			}
		}
	}
	return nil
}

// cosine returns the cosine similarity of two equal-length vectors, clamped to
// [-1, 1]. A zero vector has no direction and scores 0 against anything.
func cosine(a, b []float64) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
	}
	for _, x := range b {
		nb += x * x
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return math.Max(-1, math.Min(1, dot/(math.Sqrt(na)*math.Sqrt(nb))))
}

// lookup returns the cached vector for fp, checking memory first and promoting
// a disk hit into memory. Missing and corrupt entries both report a miss; the
// embedding is recomputed by the caller either way.
func (ix *Index) lookup(fp string) ([]float64, bool) {
	if v, ok := ix.memGet(fp); ok {
		return v, true
	}
	if v, ok := ix.readDisk(fp); ok {
		ix.remember(fp, v)
		return v, true
	}
	return nil, false
}

func (ix *Index) memGet(fp string) ([]float64, bool) {
	ix.mu.Lock()
	v, ok := ix.mem[fp]
	ix.mu.Unlock()
	return v, ok
}

func (ix *Index) remember(fp string, v []float64) {
	ix.mu.Lock()
	ix.mem[fp] = v
	ix.mu.Unlock()
}

// writeDisk stores one entry atomically: temp file in the cache directory,
// sync, then rename over the final name. All failures are ignored — the disk
// cache is an optimization, and search results never depend on it.
func (ix *Index) writeDisk(fp string, vec []float64) {
	if ix.cacheDir == "" {
		return
	}
	buf := encodeEntry(vec)
	if err := os.MkdirAll(ix.cacheDir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(ix.cacheDir, fp+".tmp-*")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(buf); err != nil {
		os.Remove(name)
		return
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return
	}
	if err := os.Rename(name, ix.diskPath(fp)); err != nil {
		os.Remove(name)
	}
}

// readDisk returns the cached vector for fp, or false when absent, unreadable,
// or corrupt. A corrupt entry is removed best-effort so the next successful
// write repairs it; search recovers by recomputation regardless.
func (ix *Index) readDisk(fp string) ([]float64, bool) {
	if ix.cacheDir == "" {
		return nil, false
	}
	path := ix.diskPath(fp)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	vec, err := decodeEntry(data)
	if err != nil {
		os.Remove(path)
		return nil, false
	}
	return vec, true
}

func (ix *Index) diskPath(fp string) string {
	return filepath.Join(ix.cacheDir, fp+".bin")
}

// encodeEntry packs the dimension and the vector as little-endian bytes behind
// a CRC32. Float64 keeps cached scores bit-identical to freshly computed ones.
func encodeEntry(vec []float64) []byte {
	buf := make([]byte, 4+8*len(vec)+4)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(vec)))
	for i, x := range vec {
		binary.LittleEndian.PutUint64(buf[4+8*i:12+8*i], math.Float64bits(x))
	}
	binary.LittleEndian.PutUint32(buf[len(buf)-4:], crc32.ChecksumIEEE(buf[:len(buf)-4]))
	return buf
}

// decodeEntry rejects short, over-long, checksum-failed, or dimensionless
// payloads; any rejection is treated as cache corruption and recomputed.
func decodeEntry(data []byte) ([]float64, error) {
	if len(data) < 8 {
		return nil, errors.New("truncated header")
	}
	dim := binary.LittleEndian.Uint32(data[0:4])
	if dim == 0 || dim > 1<<28 {
		return nil, errors.New("implausible dimension")
	}
	if int64(len(data)) != 4+8*int64(dim)+4 {
		return nil, errors.New("length does not match dimension")
	}
	body := data[:4+8*int64(dim)]
	if crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(data[len(body):]) {
		return nil, errors.New("checksum mismatch")
	}
	vec := make([]float64, dim)
	for i := range vec {
		vec[i] = math.Float64frombits(binary.LittleEndian.Uint64(data[4+8*i : 12+8*i]))
	}
	return vec, nil
}
