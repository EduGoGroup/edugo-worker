package pdf

import (
	"context"
	"io"
)

// Extractor define la interfaz para extractores de texto desde PDF
type Extractor interface {
	// ExtractWithMetadata extracts the PDF's text and metadata. pageRange bounds the
	// pages that are read; its zero value (PageRange{}) is the whole document.
	ExtractWithMetadata(ctx context.Context, reader io.Reader, pageRange PageRange) (*ExtractionResult, error)
}

// Page is one page of the extracted range: its PDF index (1-based, also when an
// earlier page could not be read) and its cleaned text ("" if it could not be read).
// Images lists the page's images; it is empty when the page images are off, and also
// when the tools failed on that page.
type Page struct {
	Number int
	Text   string
	Images []Image
}

// ImageKind says where an image of a page comes from.
type ImageKind string

const (
	// ImageKindRenderedPage is the whole page rendered to an image (pdftoppm).
	ImageKindRenderedPage ImageKind = "rendered_page"
	// ImageKindEmbedded is a raster image embedded in the page (pdfimages).
	ImageKindEmbedded ImageKind = "embedded"
)

// Image describes one image of a page: its kind, its size in pixels and its weight in
// bytes as a PNG. It carries no content: the file is deleted before the next page.
type Image struct {
	Kind   ImageKind
	Width  int
	Height int
	Bytes  int64
}

// PageRange bounds the pages to extract, both ends inclusive and 1-based. A zero
// (or negative) end means that end is open: PageRange{} is the whole document.
type PageRange struct {
	From int
	To   int
}

// IsSet reports whether the range bounds at least one end.
func (r PageRange) IsSet() bool {
	return r.From > 0 || r.To > 0
}

// ExtractionResult contiene el resultado de la extracción
type ExtractionResult struct {
	Text      string            // Cleaned extracted text (of the range's pages)
	RawText   string            // Texto sin procesar
	PageCount int               // Pages of the whole document
	WordCount int               // Número de palabras
	Metadata  map[string]string // Metadatos del PDF (autor, título, etc.)
	HasImages bool              // A page of the range has an embedded image (false with the page images off)
	IsScanned bool              // Si es un PDF escaneado (sin texto)
	// Pages holds the pages of the range in order, each with its own cleaned text.
	// Their words, in order, are exactly the words of Text.
	Pages []Page
}

// Cleaner define la interfaz para limpiadores de texto
type Cleaner interface {
	// Clean limpia y normaliza texto extraído de PDF
	Clean(text string) string

	// RemoveHeaders elimina encabezados y pies de página
	RemoveHeaders(text string) string

	// NormalizeSpaces normaliza espacios en blanco
	NormalizeSpaces(text string) string
}
