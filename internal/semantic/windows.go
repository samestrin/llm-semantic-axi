package semantic

import "strings"

// WindowUncovered chunks each run of lines in content that no chunk covers
// into text windows with generic, numbered by their lines in the file and
// carrying lang when it is not empty (otherwise the generic chunker's
// language). Runs holding only whitespace are skipped: they are the gaps
// between definitions, not dropped code.
//
// It lives here rather than beside treesitter.Fallback so that chunkers in this
// package can call it too: treesitter imports semantic, not the other way.
//
// It returns no error because the generic chunker cannot fail: it splits text
// by size and never rejects it.
func WindowUncovered(path string, content []byte, chunks []Chunk, lang string, generic *GenericChunker) []Chunk {
	lines := strings.Split(string(content), "\n")
	covered := make([]bool, len(lines)+1) // 1-based
	for _, c := range chunks {
		for l := max(c.StartLine, 1); l <= c.EndLine && l <= len(lines); l++ {
			covered[l] = true
		}
	}

	var windows []Chunk
	for start := 1; start <= len(lines); start++ {
		if covered[start] {
			continue
		}
		end := start
		for end < len(lines) && !covered[end+1] {
			end++
		}
		text := strings.Join(lines[start-1:end], "\n")
		if strings.TrimSpace(text) != "" {
			got, _ := generic.Chunk(path, []byte(text))
			for _, w := range got {
				w.StartLine += start - 1
				w.EndLine += start - 1
				w.ID = w.GenerateID()
				if lang != "" {
					w.Language = lang
				}
				windows = append(windows, w)
			}
		}
		start = end
	}
	return windows
}
