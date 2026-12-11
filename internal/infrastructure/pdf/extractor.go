package pdf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/ledongthuc/pdf"
)

const (
	// Límites de validación
	minWordsPerPage  = 10 // Mínimo de palabras por página para considerar que tiene texto
	scannedThreshold = 50 // Menos de 50 palabras en todo el PDF = probablemente escaneado
)

var (
	// ErrPDFTooLarge indica que el PDF excede el tamaño máximo
	ErrPDFTooLarge = errors.New("PDF demasiado grande")
	// ErrPDFEmpty indica que el PDF está vacío
	ErrPDFEmpty = errors.New("PDF vacío o corrupto")
	// ErrPDFScanned indica que el PDF parece estar escaneado (sin texto extraíble)
	ErrPDFScanned = errors.New("PDF escaneado sin texto extraíble - requiere OCR")
	// ErrPDFCorrupt indica que el PDF está corrupto
	ErrPDFCorrupt = errors.New("PDF corrupto o inválido")
	// ErrPageRangeOutOfDocument reports that the requested range starts after the
	// document's last page.
	ErrPageRangeOutOfDocument = errors.New("el rango de páginas empieza después del final del documento")
	// ErrPageRangeWithoutText reports that the requested pages have no extractable
	// text (the "scanned" thresholds, measured only over those pages).
	ErrPageRangeWithoutText = errors.New("las páginas del rango no tienen texto extraíble")
	// ErrInvalidMaxBytes reports that the extractor was built without a valid size cap.
	ErrInvalidMaxBytes = errors.New("el tope de tamaño del PDF debe ser mayor que 0")
)

// metadataKeys son las entradas del diccionario Info que se copian a Metadata.
// Se emiten en minúscula (title, author, …) como equivalente disponible en
// ledongthuc/pdf del antiguo mapa vacío.
var metadataKeys = []string{"Title", "Author", "Subject", "Keywords", "Creator", "Producer"}

type PDFExtractor struct {
	logger   logger.Logger
	cleaner  Cleaner
	maxBytes int64
	// images fetches the images of each page; nil when the page images are off.
	images PageImageSource
}

// Option configures the extractor beyond its size cap.
type Option func(*PDFExtractor) error

// WithImages turns on the images of each page with the given settings
// (material_pipeline.images_*). Off, it does nothing: no program is looked up or run.
// On, pdftoppm and pdfimages must be installed or NewExtractor fails with
// ErrImageToolMissing, naming the program and the key.
func WithImages(s ImageSettings) Option {
	return withImages(s, runCommand, exec.LookPath, "")
}

// withImages is WithImages with its seams: the program runner, the PATH lookup and
// the root of the temporary directories.
func withImages(s ImageSettings, run commandRunner, lookPath lookPathFunc, tempRoot string) Option {
	return func(e *PDFExtractor) error {
		if !s.Enabled {
			return nil
		}
		src, err := newPopplerImageSource(s, run, lookPath, tempRoot)
		if err != nil {
			return err
		}
		e.images = src
		return nil
	}
}

// NewExtractor builds the PDF extractor. maxBytes is mandatory: it is the same cap
// as the download (material_pipeline.download_max_bytes), which the worker and the
// harness pass from the configuration, its single source. A value <= 0 is rejected
// with ErrInvalidMaxBytes. The options are optional: without them the extractor reads
// only text, as always.
func NewExtractor(log logger.Logger, maxBytes int64, opts ...Option) (Extractor, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("%w: %d", ErrInvalidMaxBytes, maxBytes)
	}
	e := &PDFExtractor{
		logger:   log,
		cleaner:  NewCleaner(),
		maxBytes: maxBytes,
	}
	for _, opt := range opts {
		if err := opt(e); err != nil {
			return nil, err
		}
	}
	return e, nil
}

func (e *PDFExtractor) ExtractWithMetadata(ctx context.Context, reader io.Reader, pageRange PageRange) (*ExtractionResult, error) {
	e.logger.Debug("iniciando extracción de PDF")

	// Validar entrada
	if reader == nil {
		return nil, ErrPDFEmpty
	}

	// Read the data under the size cap
	reader = io.LimitReader(reader, e.maxBytes+1)
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("error leyendo PDF: %w", err)
	}

	// Validar tamaño
	if len(data) == 0 {
		return nil, ErrPDFEmpty
	}

	if int64(len(data)) > e.maxBytes {
		sizeMB := float64(len(data)) / (1024 * 1024)
		e.logger.Warn("PDF excede tamaño máximo", "size_mb", sizeMB, "max_mb", float64(e.maxBytes)/(1024*1024))
		return nil, ErrPDFTooLarge
	}

	e.logger.Debug("PDF leído", "size_bytes", len(data))

	// Extraer texto y metadatos con ledongthuc/pdf (soporta Type0/CID Identity-H).
	extracted, err := e.extract(ctx, data, pageRange)
	if err != nil {
		return nil, err
	}

	if extracted.pageCount == 0 {
		e.logger.Warn("PDF sin páginas")
		return nil, ErrPDFEmpty
	}

	rawText := extracted.rawText
	cleanText := e.cleaner.Clean(rawText)
	totalWords := len(strings.Fields(cleanText))

	// Without a range the thresholds are measured over the whole document, as always;
	// with a range, only over its pages, and their failure is ErrPageRangeWithoutText.
	// A range that ends up covering every page is the whole document: it fails as
	// the document does without a range.
	scannedErr := ErrPDFScanned
	if pageRange.IsSet() && extracted.rangePages < extracted.pageCount {
		scannedErr = ErrPageRangeWithoutText
		if extracted.rangePages == 0 {
			e.logger.Warn("el rango de páginas no contiene ninguna página",
				"page_from", pageRange.From, "page_to", pageRange.To, "pages", extracted.pageCount)
			return nil, scannedErr
		}
	}

	// Detección mejorada de PDFs escaneados
	avgWordsPerPage := float64(totalWords) / float64(extracted.rangePages)
	isScanned := e.detectScannedPDF(totalWords, extracted.rangePages, extracted.pagesWithText, avgWordsPerPage)

	if isScanned {
		e.logger.Warn("PDF escaneado detectado",
			"total_words", totalWords,
			"pages", extracted.rangePages,
			"pages_with_text", extracted.pagesWithText,
			"avg_words_per_page", avgWordsPerPage,
			"page_range", pageRange.IsSet(),
		)
		return nil, scannedErr
	}

	// Validar que haya contenido mínimo útil
	if totalWords < minWordsPerPage {
		e.logger.Warn("PDF con muy poco texto", "words", totalWords, "pages", extracted.rangePages, "page_range", pageRange.IsSet())
		return nil, scannedErr
	}

	e.logger.Info("extracción completada",
		"pages", extracted.pageCount,
		"words", totalWords,
		"pages_with_text", extracted.pagesWithText,
		"avg_words_per_page", avgWordsPerPage,
		"page_from", extracted.firstPage,
		"page_to", extracted.lastPage,
	)

	return &ExtractionResult{
		Text:      cleanText,
		RawText:   rawText,
		PageCount: extracted.pageCount,
		WordCount: totalWords,
		Metadata:  extracted.metadata,
		// HasImages is true when a page of the range has an embedded image; with the
		// page images off it stays false.
		HasImages: hasEmbeddedImages(extracted.pages),
		IsScanned: false,
		Pages:     extracted.pages,
	}, nil
}

// extraction agrupa lo que produce el recorrido del PDF antes de limpiar/validar.
type extraction struct {
	rawText       string
	pageCount     int // pages of the whole document
	firstPage     int // first page of the range actually read
	lastPage      int // last page of the range actually read (page_to clamped to pageCount)
	rangePages    int // pages in the range: lastPage-firstPage+1, or 0 if empty
	pagesWithText int // pages of the range with at least minWordsPerPage words
	pages         []Page
	metadata      map[string]string
}

// extract recorre el PDF con ledongthuc/pdf y devuelve el texto crudo, el conteo
// de páginas y los metadatos. El linaje rsc.io/pdf entra en panic ante xrefs o
// estructuras rotas, por eso todo el recorrido va envuelto en un recover()
// defensivo que se traduce a ErrPDFCorrupt.
//
// With the page images on, the PDF is opened for them once the range is known and
// each page of the range asks for its images; the temporary files are removed when
// extract returns, also on the recover() path and on a cancelled context.
func (e *PDFExtractor) extract(ctx context.Context, data []byte, pageRange PageRange) (result extraction, err error) {
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("panic extrayendo PDF (estructura/xref corrupta)", "panic", r)
			result = extraction{}
			err = fmt.Errorf("%w: %v", ErrPDFCorrupt, r)
		}
	}()

	r, rerr := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if rerr != nil {
		e.logger.Error("error abriendo PDF", "error", rerr)
		return extraction{}, fmt.Errorf("%w: %v", ErrPDFCorrupt, rerr)
	}

	pageCount := r.NumPage()
	if pageCount <= 0 {
		// Sin páginas: el llamador lo mapea a ErrPDFEmpty.
		return extraction{pageCount: 0, metadata: map[string]string{}}, nil
	}

	// The range is applied here: a page_to past the end is clamped to the total, and
	// a page_from past the end is its own error.
	first, last := 1, pageCount
	if pageRange.From > 0 {
		first = pageRange.From
	}
	if pageRange.To > 0 && pageRange.To < pageCount {
		last = pageRange.To
	}
	if first > pageCount {
		e.logger.Warn("el rango de páginas empieza después del final del documento",
			"page_from", pageRange.From, "page_to", pageRange.To, "pages", pageCount)
		return extraction{}, fmt.Errorf("%w: página %d de %d", ErrPageRangeOutOfDocument, first, pageCount)
	}

	e.logger.Debug("extrayendo texto de páginas", "total_pages", pageCount, "page_from", first, "page_to", last)

	doc := e.openImages(ctx, data)
	if doc != nil {
		defer func() {
			if cerr := doc.Close(); cerr != nil {
				e.logger.Warn("no se pudieron borrar los temporales de las imágenes", "error", cerr.Error())
			}
		}()
	}

	var textBuilder strings.Builder
	pagesWithText := 0
	fonts := make(map[string]*pdf.Font)
	pages := make([]Page, 0, max(last-first+1, 0))

	for i := first; i <= last; i++ {
		// Verificar contexto de cancelación
		select {
		case <-ctx.Done():
			return extraction{}, ctx.Err()
		default:
		}

		images, ierr := e.pageImages(ctx, doc, i)
		if ierr != nil {
			return extraction{}, ierr
		}

		p := r.Page(i)
		// Cachear las fuentes por nombre para no re-parsear el charmap en cada texto.
		for _, name := range p.Fonts() {
			if _, ok := fonts[name]; !ok {
				f := p.Font(name)
				fonts[name] = &f
			}
		}

		pageText, perr := p.GetPlainText(fonts)
		if perr != nil {
			e.logger.Warn("error extrayendo texto de página", "page", i, "error", perr.Error())
			pages = append(pages, Page{Number: i, Images: images})
			continue
		}

		if len(strings.Fields(pageText)) >= minWordsPerPage {
			pagesWithText++
		}

		textBuilder.WriteString(pageText)
		textBuilder.WriteString("\n")
		// The cleaner works line by line and the pages are joined with "\n", so the
		// words of each page cleaned alone are, in order, the words of the whole
		// cleaned text. Text keeps being cleaned once over the joined pages.
		pages = append(pages, Page{Number: i, Text: e.cleaner.Clean(pageText), Images: images})
	}

	if e.images != nil {
		e.logImages(pages)
	}

	return extraction{
		rawText:       textBuilder.String(),
		pageCount:     pageCount,
		firstPage:     first,
		lastPage:      last,
		rangePages:    max(last-first+1, 0),
		pagesWithText: pagesWithText,
		pages:         pages,
		metadata:      extractMetadata(r),
	}, nil
}

// openImages opens the PDF for the page images. Off, it returns nil without touching
// the disk; if it cannot be opened, the document goes on without images.
func (e *PDFExtractor) openImages(ctx context.Context, data []byte) PageImageDocument {
	if e.images == nil {
		return nil
	}
	doc, err := e.images.Open(ctx, data)
	if err != nil {
		e.logger.Warn("no se pudo preparar el PDF para sacar sus imágenes; el documento queda sin imágenes",
			"error", err.Error())
		return nil
	}
	return doc
}

// pageImages asks for the images of one page. A tool that fails or exceeds the
// timeout leaves the page without images and the extraction goes on (proposal 4 of
// AR-PDF.4); only a cancelled context stops it.
func (e *PDFExtractor) pageImages(ctx context.Context, doc PageImageDocument, page int) ([]Image, error) {
	if doc == nil {
		return nil, nil
	}
	images, err := doc.PageImages(ctx, page)
	if err == nil {
		return images, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if errors.Is(err, ErrPageImagesTimeout) {
		e.logger.Warn("las imágenes de la página se pasaron del tope de tiempo; la página queda sin imágenes",
			"page", page, "error", err.Error())
	} else {
		e.logger.Warn("no se pudieron sacar las imágenes de la página; la página queda sin imágenes",
			"page", page, "error", err.Error())
	}
	return nil, nil
}

// logImages writes the document's line with how many images each page had, as
// "page:rendered+embedded" pairs.
func (e *PDFExtractor) logImages(pages []Page) {
	var perPage strings.Builder
	rendered, embedded, without := 0, 0, 0
	for i, p := range pages {
		r, em := countImages(p.Images)
		rendered += r
		embedded += em
		if len(p.Images) == 0 {
			without++
		}
		if i > 0 {
			perPage.WriteByte(' ')
		}
		perPage.WriteString(strconv.Itoa(p.Number) + ":" + strconv.Itoa(r) + "+" + strconv.Itoa(em))
	}
	e.logger.Info("imágenes por página (página:renderizadas+incrustadas)",
		"per_page", perPage.String(),
		"rendered", rendered,
		"embedded", embedded,
		"pages_without_images", without,
	)
}

// countImages counts the rendered and the embedded images of a page.
func countImages(images []Image) (rendered, embedded int) {
	for _, img := range images {
		switch img.Kind {
		case ImageKindRenderedPage:
			rendered++
		case ImageKindEmbedded:
			embedded++
		}
	}
	return rendered, embedded
}

// hasEmbeddedImages reports whether a page has an embedded image.
func hasEmbeddedImages(pages []Page) bool {
	for _, p := range pages {
		if _, em := countImages(p.Images); em > 0 {
			return true
		}
	}
	return false
}

// extractMetadata copia el diccionario Info del PDF (si existe) al mapa de
// metadatos. Claves en minúscula; los valores usan Value.Text() para decodificar
// correctamente los strings PDF (incluido UTF-16).
func extractMetadata(r *pdf.Reader) map[string]string {
	m := make(map[string]string)
	info := r.Trailer().Key("Info")
	if info.IsNull() {
		return m
	}
	for _, key := range metadataKeys {
		v := info.Key(key)
		if v.IsNull() {
			continue
		}
		if s := strings.TrimSpace(v.Text()); s != "" {
			m[strings.ToLower(key)] = s
		}
	}
	return m
}

// detectScannedPDF detecta si un PDF probablemente está escaneado usando múltiples heurísticas
func (e *PDFExtractor) detectScannedPDF(totalWords, pageCount, pagesWithText int, avgWordsPerPage float64) bool {
	// Heurística 1: Muy pocas palabras en total
	if totalWords < scannedThreshold {
		return true
	}

	// Heurística 2: Menos del 25% de las páginas tienen texto significativo
	textPageRatio := float64(pagesWithText) / float64(pageCount)
	if textPageRatio < 0.25 {
		e.logger.Debug("bajo ratio de páginas con texto", "ratio", textPageRatio)
		return true
	}

	// Heurística 3: Promedio muy bajo de palabras por página
	if avgWordsPerPage < float64(minWordsPerPage) {
		e.logger.Debug("promedio bajo de palabras por página", "avg", avgWordsPerPage)
		return true
	}

	return false
}

var _ Extractor = (*PDFExtractor)(nil)
