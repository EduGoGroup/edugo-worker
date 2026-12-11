package pdf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakePoppler doubles pdftoppm and pdfimages: it records every call and writes real
// PNG files where the programs would, so the source measures them as it would in
// production.
type fakePoppler struct {
	mu        sync.Mutex
	calls     [][]string
	lookups   []string
	missing   string      // program the lookup does not find
	embedded  map[int]int // embedded images per page
	masks     map[int]int // smask rows per page (listed and extracted, never counted)
	failPage  int         // page on which pdftoppm fails
	failList  int         // page on which pdfimages -list fails, after a good render
	blockPage int         // page on which pdftoppm waits for its context to end
	onCall    func(page int)
}

func (f *fakePoppler) lookPath(program string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups = append(f.lookups, program)
	if program == f.missing {
		return "", fmt.Errorf("exec: %q: executable file not found in $PATH", program)
	}
	return "/fake/bin/" + program, nil
}

func (f *fakePoppler) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakePoppler) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.lookups)
}

// pages returns the page (-f) of every call to the given program, in order.
func (f *fakePoppler) pages(program string) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for _, c := range f.calls {
		if filepath.Base(c[0]) == program {
			out = append(out, argPage(c[1:]))
		}
	}
	return out
}

func argPage(args []string) int {
	for i, a := range args {
		if a == "-f" && i+1 < len(args) {
			n, _ := strconv.Atoi(args[i+1])
			return n
		}
	}
	return 0
}

func (f *fakePoppler) run(ctx context.Context, program string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string{program}, args...))
	f.mu.Unlock()
	page := argPage(args)
	if f.onCall != nil {
		f.onCall(page)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	switch filepath.Base(program) {
	case pdftoppmProgram:
		if page == f.blockPage {
			<-ctx.Done()
			return nil, fmt.Errorf("pdftoppm: %w", ctx.Err())
		}
		if page == f.failPage {
			return nil, errors.New("pdftoppm: exit status 1: Syntax Error: broken page")
		}
		return nil, writePNG(args[len(args)-1]+".png", 85, 110)
	case pdfimagesProgram:
		images, masks := f.embedded[page], f.masks[page]
		if args[0] == "-list" && page == f.failList {
			return nil, errors.New("pdfimages: exit status 1: Syntax Error: broken xref")
		}
		if args[0] == "-list" {
			var b strings.Builder
			b.WriteString("page   num  type   width height color comp bpc  enc interp  object ID x-ppi y-ppi size ratio\n")
			b.WriteString("--------------------------------------------------------------------------------------------\n")
			for i := 0; i < images+masks; i++ {
				kind := "image"
				if i >= images {
					kind = "smask"
				}
				fmt.Fprintf(&b, "%4d %5d %-6s   320   200  rgb     3   8  jpeg   no        %d  0    96    96 11.9K 6.4%%\n", page, i, kind, 6+i)
			}
			return []byte(b.String()), nil
		}
		root := args[len(args)-1]
		for i := 0; i < images+masks; i++ {
			if err := writePNG(fmt.Sprintf("%s-%03d.png", root, i), 32, 20); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	return nil, fmt.Errorf("programa inesperado %s", program)
}

func writePNG(path string, w, h int) error {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

// logEntry is one line written to the recordingLogger.
type logEntry struct {
	level  string
	msg    string
	fields []interface{}
}

// recordingLogger keeps every line, to assert the warnings and the images line.
type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

func (l *recordingLogger) add(level, msg string, fields []interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, logEntry{level, msg, fields})
}

func (l *recordingLogger) Debug(msg string, fields ...interface{}) { l.add("debug", msg, fields) }
func (l *recordingLogger) Info(msg string, fields ...interface{})  { l.add("info", msg, fields) }
func (l *recordingLogger) Warn(msg string, fields ...interface{})  { l.add("warn", msg, fields) }
func (l *recordingLogger) Error(msg string, fields ...interface{}) { l.add("error", msg, fields) }
func (l *recordingLogger) Fatal(msg string, fields ...interface{}) { l.add("fatal", msg, fields) }
func (l *recordingLogger) With(...interface{}) logger.Logger       { return l }
func (l *recordingLogger) Sync() error                             { return nil }

func (l *recordingLogger) find(level, msgPrefix string) []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logEntry
	for _, e := range l.entries {
		if e.level == level && strings.HasPrefix(e.msg, msgPrefix) {
			out = append(out, e)
		}
	}
	return out
}

func field(e logEntry, key string) interface{} {
	for i := 0; i+1 < len(e.fields); i += 2 {
		if e.fields[i] == key {
			return e.fields[i+1]
		}
	}
	return nil
}

var imagesOn = ImageSettings{Enabled: true, RenderDPI: 100, PageTimeout: 5 * time.Second}

// imagesExtractor builds the real extractor with the doubled programs and a temporary
// root of its own, which every test checks is left empty.
func imagesExtractor(t *testing.T, f *fakePoppler, s ImageSettings) (*PDFExtractor, *recordingLogger, string) {
	t.Helper()
	log := &recordingLogger{}
	root := t.TempDir()
	ex, err := NewExtractor(log, testMaxBytes, withImages(s, f.run, f.lookPath, root))
	require.NoError(t, err)
	return ex.(*PDFExtractor), log, root
}

func threeTextPages(t *testing.T) []byte {
	t.Helper()
	return buildTestPDF(t, []string{textPage("uno", 40), textPage("dos", 40), textPage("tres", 40)})
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nada debe quedar en el directorio temporal")
}

func countKinds(images []Image) (rendered, embedded int) { return countImages(images) }

// Off, it does not exist: the double gets no call (not even the program lookup),
// no temporary file is created and every page has an empty list.
func TestImages_OffRunsNothing(t *testing.T) {
	f := &fakePoppler{embedded: map[int]int{2: 1}}
	ex, log, root := imagesExtractor(t, f, ImageSettings{Enabled: false, RenderDPI: 100, PageTimeout: time.Second})
	assert.Nil(t, ex.images)

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(threeTextPages(t)), PageRange{})
	require.NoError(t, err)

	assert.Zero(t, f.callCount(), "apagado no se ejecuta ningún programa")
	assert.Zero(t, f.lookupCount(), "apagado no se buscan los programas")
	require.Len(t, res.Pages, 3)
	for _, p := range res.Pages {
		assert.Empty(t, p.Images, "página %d", p.Number)
	}
	assert.False(t, res.HasImages)
	assert.Empty(t, log.find("info", "imágenes por página"), "apagado no hay línea de imágenes")
	assertEmptyDir(t, root)
}

// The existing callers (without options) stay as they were.
func TestImages_NoOptionIsTextOnly(t *testing.T) {
	ex, err := NewExtractor(newTestLogger(), testMaxBytes)
	require.NoError(t, err)
	assert.Nil(t, ex.(*PDFExtractor).images)
}

func TestImages_OnFillsEveryPageAndTheLogLine(t *testing.T) {
	f := &fakePoppler{embedded: map[int]int{2: 1}, masks: map[int]int{2: 1}}
	ex, log, root := imagesExtractor(t, f, imagesOn)

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(threeTextPages(t)), PageRange{})
	require.NoError(t, err)

	require.Len(t, res.Pages, 3)
	for _, p := range res.Pages {
		r, em := countKinds(p.Images)
		assert.Equal(t, 1, r, "una renderizada en la página %d", p.Number)
		wantEmbedded := 0
		if p.Number == 2 {
			wantEmbedded = 1 // the smask belongs to the image and is not counted
		}
		assert.Equal(t, wantEmbedded, em, "incrustadas de la página %d", p.Number)
		for _, img := range p.Images {
			assert.Positive(t, img.Width)
			assert.Positive(t, img.Height)
			assert.Positive(t, img.Bytes)
		}
	}
	assert.Equal(t, Image{Kind: ImageKindRenderedPage, Width: 85, Height: 110, Bytes: res.Pages[0].Images[0].Bytes}, res.Pages[0].Images[0])
	assert.True(t, res.HasImages)

	lines := log.find("info", "imágenes por página")
	require.Len(t, lines, 1, "una línea por documento")
	assert.Equal(t, "1:1+0 2:1+1 3:1+0", field(lines[0], "per_page"))
	assert.Equal(t, 3, field(lines[0], "rendered"))
	assert.Equal(t, 1, field(lines[0], "embedded"))
	assert.Equal(t, 0, field(lines[0], "pages_without_images"))

	// Fixed arguments, no shell: the program path from the lookup and the page twice.
	first := f.calls[0]
	assert.Equal(t, "/fake/bin/pdftoppm", first[0])
	assert.Equal(t, []string{"-png", "-r", "100", "-f", "1", "-l", "1", "-singlefile"}, first[1:9])
	assertEmptyDir(t, root)
}

// With no embedded image in the list, pdfimages is not called to extract.
func TestImages_NoEmbeddedSkipsTheExtraction(t *testing.T) {
	f := &fakePoppler{}
	ex, _, root := imagesExtractor(t, f, imagesOn)

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(threeTextPages(t)), PageRange{})
	require.NoError(t, err)
	assert.False(t, res.HasImages)
	assert.Equal(t, 6, f.callCount(), "pdftoppm y pdfimages -list por página, nada más")
	assertEmptyDir(t, root)
}

func TestImages_TextUnchangedWithImages(t *testing.T) {
	data := threeTextPages(t)
	without, err := newTestExtractor(t, testMaxBytes).ExtractWithMetadata(context.Background(), bytes.NewReader(data), PageRange{})
	require.NoError(t, err)

	ex, _, _ := imagesExtractor(t, &fakePoppler{embedded: map[int]int{1: 2}}, imagesOn)
	with, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(data), PageRange{})
	require.NoError(t, err)

	assert.Equal(t, without.Text, with.Text)
	assert.Equal(t, without.RawText, with.RawText)
	require.Len(t, with.Pages, len(without.Pages))
	for i := range without.Pages {
		assert.Equal(t, without.Pages[i].Number, with.Pages[i].Number)
		assert.Equal(t, without.Pages[i].Text, with.Pages[i].Text)
	}
}

func TestImages_OnlyThePagesOfTheRange(t *testing.T) {
	f := &fakePoppler{}
	ex, _, root := imagesExtractor(t, f, imagesOn)
	data := buildTestPDF(t, []string{textPage("a", 40), textPage("b", 40), textPage("c", 40), textPage("d", 40)})

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(data), PageRange{From: 2, To: 3})
	require.NoError(t, err)

	assert.Equal(t, []int{2, 3}, pageNumbers(res.Pages))
	assert.Equal(t, []int{2, 3}, f.pages(pdftoppmProgram))
	assert.Equal(t, []int{2, 3}, f.pages(pdfimagesProgram))
	assertEmptyDir(t, root)
}

// A page without text (empty) still gets its images.
func TestImages_PageWithoutTextStillGetsItsImages(t *testing.T) {
	f := &fakePoppler{}
	ex, _, _ := imagesExtractor(t, f, imagesOn)
	data := buildTestPDF(t, []string{textPage("a", 60), "", textPage("c", 60)})

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(data), PageRange{})
	require.NoError(t, err)
	for _, p := range res.Pages {
		assert.Len(t, p.Images, 1, "página %d", p.Number)
	}
}

func TestImages_ToolFailureLeavesThePageWithoutImages(t *testing.T) {
	f := &fakePoppler{failPage: 2}
	ex, log, root := imagesExtractor(t, f, imagesOn)

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(threeTextPages(t)), PageRange{})
	require.NoError(t, err, "una herramienta que falla no tumba la extracción")

	assert.Len(t, res.Pages[0].Images, 1)
	assert.Empty(t, res.Pages[1].Images)
	assert.Len(t, res.Pages[2].Images, 1)

	warns := log.find("warn", "no se pudieron sacar las imágenes de la página")
	require.Len(t, warns, 1)
	assert.Equal(t, 2, field(warns[0], "page"))
	assert.Contains(t, field(warns[0], "error"), "Syntax Error")
	lines := log.find("info", "imágenes por página")
	require.Len(t, lines, 1)
	assert.Equal(t, "1:1+0 2:0+0 3:1+0", field(lines[0], "per_page"))
	assert.Equal(t, 1, field(lines[0], "pages_without_images"))
	assertEmptyDir(t, root)
}

// pdfimages failing after a good render leaves the page without any image, the
// rendered one included (proposal 4 of AR-PDF.4: the page is left without images).
func TestImages_EmbeddedFailureDropsTheRenderedPageToo(t *testing.T) {
	f := &fakePoppler{failList: 2, embedded: map[int]int{1: 1}}
	ex, log, root := imagesExtractor(t, f, imagesOn)

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(threeTextPages(t)), PageRange{})
	require.NoError(t, err)

	assert.Len(t, res.Pages[0].Images, 2)
	assert.Empty(t, res.Pages[1].Images)
	assert.Len(t, res.Pages[2].Images, 1)
	warns := log.find("warn", "no se pudieron sacar las imágenes de la página")
	require.Len(t, warns, 1)
	assert.Equal(t, 2, field(warns[0], "page"))
	lines := log.find("info", "imágenes por página")
	require.Len(t, lines, 1)
	assert.Equal(t, "1:1+1 2:0+0 3:1+0", field(lines[0], "per_page"))
	assertEmptyDir(t, root)
}

func TestImages_TimeoutLeavesThePageWithoutImages(t *testing.T) {
	f := &fakePoppler{blockPage: 1}
	ex, log, root := imagesExtractor(t, f, ImageSettings{Enabled: true, RenderDPI: 100, PageTimeout: 500 * time.Millisecond})

	res, err := ex.ExtractWithMetadata(context.Background(), bytes.NewReader(threeTextPages(t)), PageRange{})
	require.NoError(t, err, "pasarse del tope no tumba la extracción")

	assert.Empty(t, res.Pages[0].Images)
	assert.Len(t, res.Pages[1].Images, 1)
	assert.Len(t, res.Pages[2].Images, 1)

	warns := log.find("warn", "las imágenes de la página se pasaron del tope de tiempo")
	require.Len(t, warns, 1)
	assert.Equal(t, 1, field(warns[0], "page"))
	assertEmptyDir(t, root)
}

// Nothing is left on disk when the context is cancelled midway either: the
// extraction returns the cancellation.
func TestImages_CancelledMidwayLeavesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakePoppler{}
	f.onCall = func(page int) {
		if page == 2 {
			cancel()
		}
	}
	ex, _, root := imagesExtractor(t, f, imagesOn)

	_, err := ex.ExtractWithMetadata(ctx, bytes.NewReader(threeTextPages(t)), PageRange{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, f.pages(pdftoppmProgram)[2:], "no se pide la página 3")
	assertEmptyDir(t, root)
}

// Startup: on and without one of the two programs, the error names the program and
// the key with its variable, and no extractor is built.
func TestImages_StartupWithoutPrograms(t *testing.T) {
	for _, program := range []string{pdftoppmProgram, pdfimagesProgram} {
		t.Run(program, func(t *testing.T) {
			f := &fakePoppler{missing: program}
			ex, err := NewExtractor(newTestLogger(), testMaxBytes, withImages(imagesOn, f.run, f.lookPath, t.TempDir()))
			require.ErrorIs(t, err, ErrImageToolMissing)
			assert.Nil(t, ex)
			assert.Contains(t, err.Error(), program)
			assert.Contains(t, err.Error(), "material_pipeline.images_enabled")
			assert.Contains(t, err.Error(), "MATERIAL_PIPELINE_IMAGES_ENABLED")
			assert.Zero(t, f.callCount())
			t.Logf("mensaje de arranque: %v", err)
		})
	}
}

// WithImages, the production option, looks the programs up in the real PATH.
func TestImages_WithImagesUsesThePath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := NewExtractor(newTestLogger(), testMaxBytes, WithImages(imagesOn))
	require.ErrorIs(t, err, ErrImageToolMissing)
	assert.Contains(t, err.Error(), pdftoppmProgram)

	ex, err := NewExtractor(newTestLogger(), testMaxBytes, WithImages(ImageSettings{}))
	require.NoError(t, err, "apagado no busca los programas")
	assert.Nil(t, ex.(*PDFExtractor).images)
}

func TestImages_InvalidSettings(t *testing.T) {
	for _, s := range []ImageSettings{
		{Enabled: true, RenderDPI: 0, PageTimeout: time.Second},
		{Enabled: true, RenderDPI: 100, PageTimeout: 0},
	} {
		f := &fakePoppler{}
		_, err := NewExtractor(newTestLogger(), testMaxBytes, withImages(s, f.run, f.lookPath, t.TempDir()))
		require.ErrorIs(t, err, ErrInvalidImageSettings, "%+v", s)
	}
}

func TestImages_ListingParsing(t *testing.T) {
	kept, err := embeddedImageNumbers([]byte("page num type\n-----\n 1 0 image 1 1\n 1 1 smask 1 1\n 1 2 image 1 1\n 1 3 stencil 1 1\n 1 4 mask 1 1\n"))
	require.NoError(t, err)
	assert.Equal(t, map[int]bool{0: true, 2: true, 3: true}, kept, "a stencil is painted by itself; smask and mask are not")

	_, err = embeddedImageNumbers([]byte("Syntax Error\n"))
	require.Error(t, err, "sin la tabla es un fallo de la página, no cero imágenes")

	_, err = embeddedImageNumbers([]byte("page num type\n-----\n 1 x image\n"))
	require.Error(t, err)
}

// A file that is not a PNG fails the page, not the document.
func TestImages_UnreadableImageFailsThePage(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rendered.png"), []byte("no es png"), 0o600))
	_, err := measureImages(dir, "rendered*.png", ImageKindRenderedPage, nil)
	require.Error(t, err)
}
