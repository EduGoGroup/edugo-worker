package chunking

import (
	"errors"
	"fmt"
	"strings"
)

// ErrPagesMismatch reports that the words of the pages are not, in order, the words
// of the text being split: the pages cannot tell where each chunk comes from.
var ErrPagesMismatch = errors.New("chunking: las palabras de las páginas no coinciden con las del texto")

// Page is one page of the document: its number in the PDF (1-based) and its text.
type Page struct {
	Number int
	Text   string
}

// SplitPages splits text exactly like Split (same chunks, same bytes) and fills each
// chunk's PageFrom and PageTo from pages. text must be the text the pages come from:
// the words of the pages, in order, must be the words of text. Split keeps every
// word of text, in order and once, so a chunk's pages are found by word offset: the
// page holding its first word and the page holding its last one. A page without
// words never holds a word, so it does not shift the numbering.
func SplitPages(text string, pages []Page, cfg Config) ([]Chunk, error) {
	chunks := Split(text, cfg)

	pageWords := make([][]string, len(pages))
	total := 0
	for i, p := range pages {
		pageWords[i] = strings.Fields(p.Text)
		total += len(pageWords[i])
	}

	chunkWords := make([][]string, len(chunks))
	chunkTotal := 0
	for i, c := range chunks {
		chunkWords[i] = strings.Fields(c.Text)
		chunkTotal += len(chunkWords[i])
	}
	if chunkTotal != total {
		return nil, fmt.Errorf("%w: %d palabras en los trozos, %d en las páginas", ErrPagesMismatch, chunkTotal, total)
	}

	// page and inPage point at the next word to consume in the pages.
	page, inPage := 0, 0
	next := func(want string) (int, error) {
		for page < len(pages) && inPage >= len(pageWords[page]) {
			page++
			inPage = 0
		}
		if page >= len(pages) || pageWords[page][inPage] != want {
			return 0, fmt.Errorf("%w: la palabra %q no está donde se esperaba", ErrPagesMismatch, want)
		}
		inPage++
		return pages[page].Number, nil
	}

	for i := range chunks {
		for j, w := range chunkWords[i] {
			number, err := next(w)
			if err != nil {
				return nil, err
			}
			if j == 0 {
				chunks[i].PageFrom = number
			}
			chunks[i].PageTo = number
		}
	}
	return chunks, nil
}
