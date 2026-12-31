//go:build integration

package pdf

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the real pdftoppm and pdfimages (Poppler). Without them they fail:
// the page images need Poppler, and so does this gate.

var (
	harnessMaterialDir = filepath.Join("..", "..", "..", "cmd", "llm-harness", "testdata", "material")
	imagesTestdataDir  = filepath.Join("testdata", "images")
)

// imagePDFs are the three PDFs made for AR-PDF.4 and the embedded images each has.
var imagePDFs = map[string]int{
	"con_foto.pdf":        1,
	"tabla_y_formula.pdf": 0,
	"sin_imagenes.pdf":    0,
}

// allImagePDFs returns the seven PDFs of the harness and the three of AR-PDF.4.
func allImagePDFs(t *testing.T) []string {
	t.Helper()
	harness, err := filepath.Glob(filepath.Join(harnessMaterialDir, "*.pdf"))
	require.NoError(t, err)
	require.Len(t, harness, 7, "los siete PDF del arnés")
	files := append([]string{}, harness...)
	for _, name := range []string{"con_foto.pdf", "tabla_y_formula.pdf", "sin_imagenes.pdf"} {
		files = append(files, filepath.Join(imagesTestdataDir, name))
	}
	return files
}

// recordingRunner runs the real programs and records the page of every call; onCall
// runs before each one.
type recordingRunner struct {
	mu     sync.Mutex
	pages  []int
	onCall func(page int)
}

func (r *recordingRunner) run(ctx context.Context, program string, args ...string) ([]byte, error) {
	page := argPage(args)
	r.mu.Lock()
	r.pages = append(r.pages, page)
	r.mu.Unlock()
	if r.onCall != nil {
		r.onCall(page)
	}
	return runCommand(ctx, program, args...)
}

// imagesReal are the settings for the tests that run the real Poppler. The page timeout
// is generous on purpose: these tests count images, they do not measure speed, and on a
// busy machine a 5 s page timeout turned a slow render into "no image".
var imagesReal = ImageSettings{Enabled: true, RenderDPI: imagesOn.RenderDPI, PageTimeout: time.Minute}

func realImagesExtractor(t *testing.T, log logger.Logger, run commandRunner, root string) *PDFExtractor {
	t.Helper()
	ex, err := NewExtractor(log, testMaxBytes, withImages(imagesReal, run, exec.LookPath, root))
	require.NoError(t, err, "las imágenes de las páginas necesitan Poppler (pdftoppm y pdfimages)")
	return ex.(*PDFExtractor)
}

func readPDF(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func TestImagesIntegration_CountsPerPDF(t *testing.T) {
	for name, wantEmbedded := range imagePDFs {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			ex := realImagesExtractor(t, newTestLogger(), runCommand, root)

			res, err := ex.ExtractWithMetadata(context.Background(),
				bytes.NewReader(readPDF(t, filepath.Join(imagesTestdataDir, name))), PageRange{})
			require.NoError(t, err)
			require.NotEmpty(t, res.Pages)

			embedded := 0
			for _, p := range res.Pages {
				r, em := countImages(p.Images)
				assert.Equal(t, 1, r, "una renderizada en la página %d", p.Number)
				embedded += em
				for _, img := range p.Images {
					assert.Positive(t, img.Width, "%+v", img)
					assert.Positive(t, img.Height, "%+v", img)
					assert.Positive(t, img.Bytes, "%+v", img)
				}
			}
			assert.Equal(t, wantEmbedded, embedded, "incrustadas")
			assert.Equal(t, wantEmbedded > 0, res.HasImages)
			assertEmptyDir(t, root)
		})
	}
}

// On, the text does not change: with and without images, the same Text and the same
// text per page, byte for byte, in the ten PDFs.
func TestImagesIntegration_TextIdenticalWithAndWithout(t *testing.T) {
	plain := newTestExtractor(t, testMaxBytes)
	root := t.TempDir()
	withImg := realImagesExtractor(t, newTestLogger(), runCommand, root)

	for _, path := range allImagePDFs(t) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data := readPDF(t, path)
			without, err := plain.ExtractWithMetadata(context.Background(), bytes.NewReader(data), PageRange{})
			require.NoError(t, err)
			with, err := withImg.ExtractWithMetadata(context.Background(), bytes.NewReader(data), PageRange{})
			require.NoError(t, err)

			assert.Equal(t, without.Text, with.Text)
			assert.Equal(t, without.RawText, with.RawText)
			assert.Equal(t, without.WordCount, with.WordCount)
			require.Equal(t, pageNumbers(without.Pages), pageNumbers(with.Pages))
			for i := range without.Pages {
				assert.Equal(t, without.Pages[i].Text, with.Pages[i].Text, "página %d", without.Pages[i].Number)
				assert.NotEmpty(t, with.Pages[i].Images, "página %d con imágenes", with.Pages[i].Number)
			}
		})
	}
	assertEmptyDir(t, root)
}

func TestImagesIntegration_OnlyThePagesOfTheRange(t *testing.T) {
	runner := &recordingRunner{}
	root := t.TempDir()
	ex := realImagesExtractor(t, newTestLogger(), runner.run, root)

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(readSixPagePDF(t)), PageRange{From: 2, To: 4})
	require.NoError(t, err)

	assert.Equal(t, []int{2, 3, 4}, pageNumbers(res.Pages))
	for _, p := range res.Pages {
		assert.Len(t, p.Images, 1, "página %d", p.Number)
	}
	for _, page := range runner.pages {
		assert.True(t, page >= 2 && page <= 4, "se pidió la página %d, fuera del rango", page)
	}
	assertEmptyDir(t, root)
}

// Nothing is left on disk when the context is cancelled midway through the six-page PDF.
func TestImagesIntegration_CancelledMidwayLeavesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := &recordingRunner{onCall: func(page int) {
		if page == 3 {
			cancel()
		}
	}}
	root := t.TempDir()
	ex := realImagesExtractor(t, newTestLogger(), runner.run, root)

	_, err := ex.ExtractWithMetadata(ctx, bytes.NewReader(readSixPagePDF(t)), PageRange{})
	require.ErrorIs(t, err, context.Canceled)
	assertEmptyDir(t, root)
}

// timingSource wraps a source and adds up how long each page's images took.
type timingSource struct {
	inner PageImageSource
	total time.Duration
	pages int
}

func (s *timingSource) Open(ctx context.Context, data []byte) (PageImageDocument, error) {
	doc, err := s.inner.Open(ctx, data)
	if err != nil {
		return nil, err
	}
	return &timingDocument{inner: doc, source: s}, nil
}

type timingDocument struct {
	inner  PageImageDocument
	source *timingSource
}

func (d *timingDocument) PageImages(ctx context.Context, page int) ([]Image, error) {
	start := time.Now()
	images, err := d.inner.PageImages(ctx, page)
	d.source.total += time.Since(start)
	d.source.pages++
	return images, err
}

func (d *timingDocument) Close() error { return d.inner.Close() }

// The measure (not a gate, it asserts no threshold): per PDF, pages, milliseconds per
// page and KB per rendered page, at the default resolution. It also prints the log
// line of a document with the switch on.
func TestImagesIntegration_Measure(t *testing.T) {
	version, err := exec.Command("pdftoppm", "-v").CombinedOutput()
	require.NoError(t, err)
	t.Logf("Poppler: %s", strings.TrimSpace(string(version)))
	t.Logf("resolución: %d dpi; tope por página: %s", imagesReal.RenderDPI, imagesReal.PageTimeout)
	t.Logf("| PDF | páginas | ms/página | KB/página renderizada | incrustadas |")
	t.Logf("|---|---|---|---|---|")

	for _, path := range allImagePDFs(t) {
		var buf bytes.Buffer
		log := logger.NewSlogAdapter(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
		root := t.TempDir()
		ex := realImagesExtractor(t, log, runCommand, root)
		timing := &timingSource{inner: ex.images}
		ex.images = timing

		res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(readPDF(t, path)), PageRange{})
		require.NoError(t, err)
		assertEmptyDir(t, root)

		var renderedBytes int64
		rendered, embedded := 0, 0
		for _, p := range res.Pages {
			for _, img := range p.Images {
				switch img.Kind {
				case ImageKindRenderedPage:
					rendered++
					renderedBytes += img.Bytes
				case ImageKindEmbedded:
					embedded++
				}
			}
		}
		require.Positive(t, rendered)
		require.Equal(t, len(res.Pages), timing.pages)
		msPerPage := float64(timing.total.Microseconds()) / 1000 / float64(timing.pages)
		kbPerPage := float64(renderedBytes) / 1024 / float64(rendered)
		t.Logf("| %s | %d | %.0f | %.1f | %d |", filepath.Base(path), len(res.Pages), msPerPage, kbPerPage, embedded)

		if filepath.Base(path) == "con_foto.pdf" {
			for _, line := range strings.Split(buf.String(), "\n") {
				if strings.Contains(line, "imágenes por página") {
					t.Logf("línea de log: %s", line)
				}
			}
		}
	}
}
