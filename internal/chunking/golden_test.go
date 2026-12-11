package chunking_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/chunking"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
)

// updateGolden regenera testdata/golden_chunks.json. Solo se usa a mano y con el
// código de referencia: `go test ./internal/chunking -run TestGoldenChunks -update`.
var updateGolden = flag.Bool("update", false, "regenera testdata/golden_chunks.json en vez de compararlo")

const (
	goldenPath  = "testdata/golden_chunks.json"
	materialDir = "../../cmd/llm-harness/testdata/material"
)

// goldenChunk es lo que se guarda de cada trozo: su posición, su número de
// palabras y la huella de su texto.
type goldenChunk struct {
	Index  int    `json:"index"`
	Words  int    `json:"words"`
	SHA256 string `json:"sha256"`
}

type goldenDoc struct {
	PDF    string        `json:"pdf"`
	Chunks []goldenChunk `json:"chunks"`
}

type goldenConfig struct {
	TargetWords         int `json:"target_words"`
	MaxWords            int `json:"max_words"`
	MinWords            int `json:"min_words"`
	MergeThresholdWords int `json:"merge_threshold_words"`
}

type goldenFile struct {
	Config goldenConfig `json:"config"`
	Docs   []goldenDoc  `json:"docs"`
}

// productionChunkConfig carga la sección material_pipeline de config/config.yaml
// como la carga el worker y arma con ella la configuración del troceo como la arma
// internal/bootstrap/material_flow.go.
func productionChunkConfig(t *testing.T) chunking.Config {
	t.Helper()
	mp, err := config.LoadMaterialPipeline("../../config")
	if err != nil {
		t.Fatalf("cargando material_pipeline: %v", err)
	}
	return chunking.Config{
		TargetWords:         mp.ChunkTargetWords,
		MaxWords:            mp.ChunkMaxWords,
		MinWords:            mp.ChunkMinWords,
		MergeThresholdWords: mp.ChunkMergeThresholdWords,
	}
}

// TestGoldenChunks extrae y trocea los PDF del arnés con la configuración de
// producción y compara, trozo a trozo, contra el dorado generado con el código de
// antes de AR-PDF.1. Si falla, cambió el troceo: se arregla el código, no el dorado.
func TestGoldenChunks(t *testing.T) {
	cfg := productionChunkConfig(t)
	got := goldenFile{
		Config: goldenConfig{
			TargetWords:         cfg.TargetWords,
			MaxWords:            cfg.MaxWords,
			MinWords:            cfg.MinWords,
			MergeThresholdWords: cfg.MergeThresholdWords,
		},
		Docs: chunkMaterialPDFs(t, cfg),
	}

	if *updateGolden {
		raw, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatalf("serializando el dorado: %v", err)
		}
		if err := os.WriteFile(goldenPath, append(raw, '\n'), 0o644); err != nil {
			t.Fatalf("escribiendo %s: %v", goldenPath, err)
		}
		t.Logf("dorado regenerado en %s", goldenPath)
		return
	}

	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("leyendo %s: %v", goldenPath, err)
	}
	var want goldenFile
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("parseando %s: %v", goldenPath, err)
	}

	if got.Config != want.Config {
		t.Errorf("configuración del troceo: llegó %+v, el dorado se hizo con %+v", got.Config, want.Config)
	}
	if len(got.Docs) != len(want.Docs) {
		t.Fatalf("documentos: llegaron %d, el dorado tiene %d", len(got.Docs), len(want.Docs))
	}
	for i, w := range want.Docs {
		g := got.Docs[i]
		if g.PDF != w.PDF {
			t.Errorf("documento %d: llegó %s, el dorado tiene %s", i, g.PDF, w.PDF)
			continue
		}
		if len(g.Chunks) != len(w.Chunks) {
			t.Errorf("%s: %d trozos, el dorado tiene %d", w.PDF, len(g.Chunks), len(w.Chunks))
			continue
		}
		for j := range w.Chunks {
			if g.Chunks[j] != w.Chunks[j] {
				t.Errorf("%s, trozo %d: llegó %+v, el dorado tiene %+v", w.PDF, j, g.Chunks[j], w.Chunks[j])
			}
		}
	}
}

// chunkMaterialPDFs extracts each harness PDF with the real extractor and chunks
// it, in alphabetical order. It goes the same way as phase 0: SplitPages, which gives the
// same chunks as Split plus their pages.
func chunkMaterialPDFs(t *testing.T, cfg chunking.Config) []goldenDoc {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(materialDir, "*.pdf"))
	if err != nil {
		t.Fatalf("buscando los PDF: %v", err)
	}
	if len(paths) != 7 {
		t.Fatalf("se esperaban los 7 PDF de %s, hay %d", materialDir, len(paths))
	}
	sort.Strings(paths)

	extractor := newGoldenExtractor(t)

	docs := make([]goldenDoc, 0, len(paths))
	for _, p := range paths {
		docs = append(docs, chunkPDF(t, extractor, p, pdf.PageRange{}, cfg))
	}
	return docs
}

// goldenMaxBytes is a generous size cap: the golden test is not about the cap.
const goldenMaxBytes int64 = 100 * 1024 * 1024

// newGoldenExtractor builds the real extractor with a silent logger.
func newGoldenExtractor(t *testing.T) pdf.Extractor {
	t.Helper()
	log := logger.NewSlogAdapter(slog.New(slog.NewTextHandler(io.Discard, nil)))
	extractor, err := pdf.NewExtractor(log, goldenMaxBytes)
	if err != nil {
		t.Fatalf("construyendo el extractor: %v", err)
	}
	return extractor
}

// chunkPDF extracts the given range of one PDF and chunks it the way phase 0 does
// (SplitPages over the extracted text and pages).
func chunkPDF(t *testing.T, extractor pdf.Extractor, path string, pageRange pdf.PageRange, cfg chunking.Config) goldenDoc {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("leyendo %s: %v", path, err)
	}
	res, err := extractor.ExtractWithMetadata(context.Background(), bytes.NewReader(raw), pageRange)
	if err != nil {
		t.Fatalf("extrayendo %s: %v", path, err)
	}
	chunks, err := chunking.SplitPages(res.Text, toChunkPages(res.Pages), cfg)
	if err != nil {
		t.Fatalf("troceando %s por páginas: %v", path, err)
	}
	doc := goldenDoc{PDF: filepath.Base(path), Chunks: make([]goldenChunk, 0, len(chunks))}
	for _, c := range chunks {
		sum := sha256.Sum256([]byte(c.Text))
		doc.Chunks = append(doc.Chunks, goldenChunk{
			Index:  c.Seq,
			Words:  len(strings.Fields(c.Text)),
			SHA256: hex.EncodeToString(sum[:]),
		})
	}
	return doc
}

// TestGoldenChunks_FullRangeIsNoRange: on the six-page PDF, asking for pages 1 to 6,
// or 1 to 99, gives the same chunks (count, words and sha256) as asking for nothing.
func TestGoldenChunks_FullRangeIsNoRange(t *testing.T) {
	cfg := productionChunkConfig(t)
	extractor := newGoldenExtractor(t)
	path := filepath.Join(materialDir, "independencia_hispanoamerica.pdf")

	want := chunkPDF(t, extractor, path, pdf.PageRange{}, cfg)
	if len(want.Chunks) == 0 {
		t.Fatal("sin rango no salió ningún trozo")
	}
	t.Logf("sin rango: %d trozos", len(want.Chunks))
	for _, r := range []pdf.PageRange{{From: 1, To: 6}, {From: 1, To: 99}} {
		got := chunkPDF(t, extractor, path, r, cfg)
		if len(got.Chunks) != len(want.Chunks) {
			t.Fatalf("rango %d..%d: %d trozos, sin rango %d", r.From, r.To, len(got.Chunks), len(want.Chunks))
		}
		for i := range want.Chunks {
			if got.Chunks[i] != want.Chunks[i] {
				t.Fatalf("rango %d..%d, trozo %d: %+v, sin rango %+v", r.From, r.To, i, got.Chunks[i], want.Chunks[i])
			}
		}
		t.Logf("rango %d..%d: %d trozos, idénticos a sin rango (palabras y sha256)", r.From, r.To, len(got.Chunks))
	}
}
