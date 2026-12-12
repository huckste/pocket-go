// Package search ranks recording transcripts against a natural-language query
// by semantic similarity.
//
// Each Document's text is split into bounded, overlapping windows of a few
// hundred words, so a long transcript is covered end to end instead of being
// silently truncated. Windows are embedded through the caller-supplied Embed
// function (the only place transcript text leaves this package), scored by
// cosine similarity against the query, and reduced to one best excerpt per
// recording (Document.ID), highest score first with ties broken by ID.
//
// Chunk embeddings are cached in memory and privately on disk under cacheDir,
// content-addressed by model and chunk fingerprint: identical
// chunks embed once, changed transcript text or a changed model simply produces
// new keys (old entries become unreachable, never wrongly reused), and a corrupt
// cache file is removed and its embedding recomputed. The package performs no
// network, device, or model actions of its own, and never puts transcript text
// in errors.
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

// Document is one recording to search over. ID identifies the recording: every
// chunk of one ID competes for a single best hit. Text is the full transcript.
type Document struct {
	ID, Text string
}

// Hit is one ranked result: the ID of the recording whose best chunk matched,
// the text of that chunk, and its cosine similarity to the query in [-1, 1].
type Hit struct {
	ID, Excerpt string
	Score       float64
}

// Embed computes one embedding per input text, in order. The caller supplies
// it (for example an Ollama /api/embed client); this package never performs
// the network or model action itself.
type Embed func(ctx context.Context, texts []string) ([][]float64, error)

const (
	// chunkWords bounds each embedded chunk to a few hundred words, so long
	// transcripts are chunked end to end instead of truncated.
	chunkWords = 300

	// chunkOverlap words are shared by consecutive chunks, so a phrase that
	// spans a chunk boundary still matches some chunk whole.
	chunkOverlap = 50
)

// Index is a single-model search index. It is safe for concurrent use; each
// Index keeps its own memory cache and disk cache directory.
type Index struct {
	cacheDir string
	model    string
	embed    Embed

	mu  sync.Mutex
	mem map[string][]float64
}

// New returns an Index that embeds through embed, keys its caches by model and
// chunk fingerprint, and persists chunk embeddings under cacheDir (created 0700
// on first write; entries are private 0600 files written atomically via temp
// file + rename). An empty cacheDir disables the disk cache, leaving the
// in-memory cache only.
func New(cacheDir, model string, embed Embed) *Index {
	return &Index{
		cacheDir: cacheDir,
		model:    model,
		embed:    embed,
		mem:      make(map[string][]float64),
	}
}

// Search embeds the query and every document chunk that is not already cached,
// ranks chunks by cosine similarity, and returns at most limit hits: the best
// chunk of each distinct Document.ID, highest score first. Equal scores are
// ordered by ID. limit <= 0 returns no hits; an empty or whitespace-only
// query is an error. Transcript text never appears in errors.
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
		return nil, nil // nothing to compare against; don't spend an embed call
	}

	docPrefix, queryPrefix := prefixesFor(ix.model)

	// Chunk every transcript end to end and fingerprint each chunk, so
	// identical chunks (including repeats across documents) embed once.
	chunkTexts := make([][]string, len(docs))
	fingerprints := make([][]string, len(docs))
	var missFPs, missTexts []string
	seenFP := make(map[string]bool)
	for i, d := range docs {
		chunkTexts[i] = chunkWordsOf(d.Text)
		fingerprints[i] = make([]string, len(chunkTexts[i]))
		for j, c := range chunkTexts[i] {
			fp := fingerprint(ix.model, c)
			fingerprints[i][j] = fp
			if seenFP[fp] {
				continue
			}
			if _, ok := ix.lookup(fp); ok {
				continue // memory or disk cache hit (disk hits are promoted)
			}
			seenFP[fp] = true
			missFPs = append(missFPs, fp)
			missTexts = append(missTexts, c)
		}
	}

	// One embed call for the query plus every uncached chunk, in fixed order:
	// texts[0] is the query, texts[1+i] corresponds to missFPs[i].
	inputs := make([]string, 0, len(missTexts)+1)
	inputs = append(inputs, queryPrefix+query)
	for _, c := range missTexts {
		inputs = append(inputs, docPrefix+c)
	}
	vecs, err := ix.embed(ctx, inputs)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	if err := validateVectors(vecs, len(inputs)); err != nil {
		return nil, err
	}
	queryVec := vecs[0]
	for i, fp := range missFPs {
		ix.remember(fp, vecs[1+i])
		ix.writeDisk(fp, vecs[1+i]) // best-effort; search never depends on it
	}

	// Score every chunk, then rank: highest score first, equal scores by ID,
	// and the first hit per ID is that recording's best chunk.
	cands := make([]Hit, 0, len(docs))
	for i := range docs {
		for j, fp := range fingerprints[i] {
			v, ok := ix.memGet(fp) // invariant: every fp is cached by now
			if !ok {
				continue
			}
			if len(v) != len(queryVec) {
				// A model tag can be updated after its chunks were cached.
				fresh, err := ix.embed(ctx, []string{docPrefix + chunkTexts[i][j]})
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
				ix.remember(fp, v)
				ix.writeDisk(fp, v)
			}
			cands = append(cands, Hit{
				ID:      docs[i].ID,
				Excerpt: chunkTexts[i][j],
				Score:   cosine(queryVec, v),
			})
		}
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

// prefixesFor returns the input prefixes the embedding model expects. Ollama's
// nomic-embed-text requires "search_document: " on indexed text and
// "search_query: " on the query; other models get none. The check tolerates
// tags ("nomic-embed-text:latest").
func prefixesFor(model string) (docPrefix, queryPrefix string) {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "nomic-embed-text") {
		return "search_document: ", "search_query: "
	}
	return "", ""
}

// chunkWordsOf splits text into overlapping windows of at most chunkWords
// whitespace-separated words, covering the transcript end to end: consecutive
// chunks share chunkOverlap words and the last chunk ends with the final word.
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

// fingerprint keys a cache entry by model and chunk text: identical chunks of
// one model share an entry, and changing either side yields a new key, so stale
// data is invalidated rather than reused.
func fingerprint(model, text string) string {
	h := sha256.New()
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write([]byte(text))
	return hex.EncodeToString(h.Sum(nil))
}

// validateVectors checks the embed function's answer: one finite vector per
// text, all of equal dimension. A bad answer is rejected before it can reach
// the caches or the ranking.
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
