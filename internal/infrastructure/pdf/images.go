package pdf

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/png" // registers the PNG decoder used to measure the images
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The two Poppler programs behind the page images (AR-PDF.4, D8 of R-138): pdftoppm
// renders the page (the main tool) and pdfimages lists and extracts its embedded images.
const (
	pdftoppmProgram  = "pdftoppm"
	pdfimagesProgram = "pdfimages"
	// imagesSwitch names the configuration key (and its variable) that turns the page
	// images on, for the startup error.
	imagesSwitch = "material_pipeline.images_enabled=true (MATERIAL_PIPELINE_IMAGES_ENABLED)"
	// maxStderrBytes bounds how much of a failing program's stderr goes into its error.
	maxStderrBytes = 512
)

var (
	// ErrImageToolMissing reports that the page images are on but a Poppler program
	// is not installed: the worker does not start.
	ErrImageToolMissing = errors.New("falta un programa de Poppler para las imágenes de las páginas")
	// ErrInvalidImageSettings reports page image settings the source cannot run with.
	ErrInvalidImageSettings = errors.New("ajustes de las imágenes de las páginas inválidos")
	// ErrPageImagesTimeout reports that the programs took longer than the per-page timeout.
	ErrPageImagesTimeout = errors.New("las imágenes de la página se pasaron del tope de tiempo")
)

// ImageSettings are the page image settings (material_pipeline.images_*). Off, the
// extractor runs no program and creates no temporary file.
type ImageSettings struct {
	Enabled     bool
	RenderDPI   int
	PageTimeout time.Duration
}

// PageImageSource prepares a PDF held in memory so the images of its pages can be
// fetched one page at a time.
type PageImageSource interface {
	Open(ctx context.Context, data []byte) (PageImageDocument, error)
}

// PageImageDocument yields the images of one page at a time. Each page's files are
// generated, measured and deleted before PageImages returns; Close deletes the rest.
type PageImageDocument interface {
	PageImages(ctx context.Context, page int) ([]Image, error)
	Close() error
}

// commandRunner runs a program with fixed arguments (no shell) and returns its
// standard output. It is the seam the tests double.
type commandRunner func(ctx context.Context, program string, args ...string) ([]byte, error)

// lookPathFunc resolves a program in the PATH (exec.LookPath outside the tests).
type lookPathFunc func(program string) (string, error)

// runCommand is the real commandRunner: the process dies when ctx is done.
func runCommand(ctx context.Context, program string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, program, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > maxStderrBytes {
			msg = msg[:maxStderrBytes]
		}
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(program), err, msg)
	}
	return out, nil
}

// popplerImageSource is the PageImageSource backed by pdftoppm and pdfimages.
type popplerImageSource struct {
	pdftoppm    string
	pdfimages   string
	dpi         int
	pageTimeout time.Duration
	run         commandRunner
	tempRoot    string // where each document's temporary directory is created; "" is os.TempDir
}

// newPopplerImageSource checks the settings and that both programs are installed.
func newPopplerImageSource(s ImageSettings, run commandRunner, lookPath lookPathFunc, tempRoot string) (*popplerImageSource, error) {
	if s.RenderDPI <= 0 {
		return nil, fmt.Errorf("%w: resolución %d", ErrInvalidImageSettings, s.RenderDPI)
	}
	if s.PageTimeout <= 0 {
		return nil, fmt.Errorf("%w: tope por página %s", ErrInvalidImageSettings, s.PageTimeout)
	}
	paths := make(map[string]string, 2)
	for _, program := range []string{pdftoppmProgram, pdfimagesProgram} {
		path, err := lookPath(program)
		if err != nil {
			return nil, fmt.Errorf("%w: %s no está instalado y %s lo necesita (instala Poppler o apaga el interruptor): %v",
				ErrImageToolMissing, program, imagesSwitch, err)
		}
		paths[program] = path
	}
	return &popplerImageSource{
		pdftoppm:    paths[pdftoppmProgram],
		pdfimages:   paths[pdfimagesProgram],
		dpi:         s.RenderDPI,
		pageTimeout: s.PageTimeout,
		run:         run,
		tempRoot:    tempRoot,
	}, nil
}

// Open writes the PDF to a file inside a temporary directory of its own.
func (s *popplerImageSource) Open(ctx context.Context, data []byte) (PageImageDocument, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(s.tempRoot, "edugo-pdf-images-*")
	if err != nil {
		return nil, fmt.Errorf("creando el directorio temporal de las imágenes: %w", err)
	}
	path := filepath.Join(dir, "document.pdf")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("escribiendo el PDF temporal de las imágenes: %w", err)
	}
	return &popplerDocument{source: s, dir: dir, pdf: path}, nil
}

// popplerDocument is one PDF opened by popplerImageSource.
type popplerDocument struct {
	source *popplerImageSource
	dir    string
	pdf    string
}

// Close deletes the document's temporary directory and everything in it.
func (d *popplerDocument) Close() error {
	return os.RemoveAll(d.dir)
}

// PageImages renders the page and extracts its embedded images under the per-page
// timeout, measures them and deletes them before returning.
func (d *popplerDocument) PageImages(ctx context.Context, page int) ([]Image, error) {
	pageCtx, cancel := context.WithTimeout(ctx, d.source.pageTimeout)
	defer cancel()

	pageDir := filepath.Join(d.dir, "page-"+strconv.Itoa(page))
	if err := os.Mkdir(pageDir, 0o700); err != nil {
		return nil, fmt.Errorf("creando el directorio de la página %d: %w", page, err)
	}
	defer func() { _ = os.RemoveAll(pageDir) }()

	images, err := d.pageImages(pageCtx, page, pageDir)
	if err != nil {
		if ctx.Err() == nil && errors.Is(pageCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w (%s): %v", ErrPageImagesTimeout, d.source.pageTimeout, err)
		}
		return nil, err
	}
	return images, nil
}

func (d *popplerDocument) pageImages(ctx context.Context, page int, pageDir string) ([]Image, error) {
	n := strconv.Itoa(page)

	// The rendered page: one PNG per page (-singlefile keeps pdftoppm from numbering it).
	renderRoot := filepath.Join(pageDir, "rendered")
	if _, err := d.source.run(ctx, d.source.pdftoppm,
		"-png", "-r", strconv.Itoa(d.source.dpi), "-f", n, "-l", n, "-singlefile", d.pdf, renderRoot); err != nil {
		return nil, err
	}
	rendered, err := measureImages(pageDir, "rendered*.png", ImageKindRenderedPage, nil)
	if err != nil {
		return nil, err
	}
	if len(rendered) != 1 {
		return nil, fmt.Errorf("%s dejó %d imágenes de la página %d, se esperaba una", pdftoppmProgram, len(rendered), page)
	}

	// The embedded images: the list says which entries are painted by themselves (image,
	// and stencil, a monochrome image painted with a color) and which are the mask of
	// another image (smask, mask), which are not counted apart.
	listing, err := d.source.run(ctx, d.source.pdfimages, "-list", "-f", n, "-l", n, d.pdf)
	if err != nil {
		return nil, err
	}
	kept, err := embeddedImageNumbers(listing)
	if err != nil {
		return nil, err
	}
	if len(kept) == 0 {
		return rendered, nil
	}
	embeddedRoot := filepath.Join(pageDir, "embedded")
	if _, err := d.source.run(ctx, d.source.pdfimages, "-png", "-f", n, "-l", n, d.pdf, embeddedRoot); err != nil {
		return nil, err
	}
	embedded, err := measureImages(pageDir, "embedded-*.png", ImageKindEmbedded, kept)
	if err != nil {
		return nil, err
	}
	if len(embedded) != len(kept) {
		return nil, fmt.Errorf("%s listó %d imágenes de la página %d y extrajo %d", pdfimagesProgram, len(kept), page, len(embedded))
	}
	return append(rendered, embedded...), nil
}

// embeddedImageNumbers reads the table of `pdfimages -list` and returns the numbers
// (the "num" column) of the entries whose type is "image" or "stencil".
func embeddedImageNumbers(listing []byte) (map[int]bool, error) {
	kept := make(map[int]bool)
	pastHeader := false
	scanner := bufio.NewScanner(bytes.NewReader(listing))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !pastHeader {
			pastHeader = strings.HasPrefix(line, "---")
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		num, err := strconv.Atoi(fields[1])
		if err != nil {
			return nil, fmt.Errorf("%s -list dio una fila ilegible %q: %w", pdfimagesProgram, line, err)
		}
		if fields[2] == "image" || fields[2] == "stencil" {
			kept[num] = true
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("leyendo la lista de %s: %w", pdfimagesProgram, err)
	}
	if !pastHeader {
		return nil, fmt.Errorf("%s -list no devolvió su tabla", pdfimagesProgram)
	}
	return kept, nil
}

// measureImages measures the PNG files of dir that match pattern, in name order. With
// kept != nil only the files whose trailing number is in kept are measured; the rest
// are left for the page directory's removal.
func measureImages(dir, pattern string, kind ImageKind, kept map[int]bool) ([]Image, error) {
	files, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		return nil, fmt.Errorf("buscando las imágenes de la página: %w", err)
	}
	sort.Strings(files)
	images := make([]Image, 0, len(files))
	for _, f := range files {
		if kept != nil {
			num, ok := trailingNumber(f)
			if !ok || !kept[num] {
				continue
			}
		}
		img, err := measureImage(f, kind)
		if err != nil {
			return nil, err
		}
		images = append(images, img)
	}
	return images, nil
}

// trailingNumber reads NNN from a file named <root>-NNN.png.
func trailingNumber(path string) (int, bool) {
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	i := strings.LastIndex(name, "-")
	if i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(name[i+1:])
	return n, err == nil
}

// measureImage reads only the PNG header (width and height) and the file size.
func measureImage(path string, kind ImageKind) (Image, error) {
	f, err := os.Open(path) // a file this source just wrote in its own temporary directory
	if err != nil {
		return Image{}, fmt.Errorf("abriendo la imagen %s: %w", filepath.Base(path), err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return Image{}, fmt.Errorf("midiendo la imagen %s: %w", filepath.Base(path), err)
	}
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return Image{}, fmt.Errorf("leyendo la cabecera de la imagen %s: %w", filepath.Base(path), err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || info.Size() <= 0 {
		return Image{}, fmt.Errorf("la imagen %s está vacía", filepath.Base(path))
	}
	return Image{Kind: kind, Width: cfg.Width, Height: cfg.Height, Bytes: info.Size()}, nil
}

var _ PageImageSource = (*popplerImageSource)(nil)
