package tool

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"sync"

	"github.com/skoowoo/axle/workspace"
)

const maxGrepFileBytes = 2 << 20

type matcher struct {
	lit    []byte
	prefix []byte
	re     *regexp.Regexp
}

type grepHit struct {
	seq  int
	line int
	text string
}

func compileMatcher(pattern string) (*matcher, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	lit, complete := re.LiteralPrefix()
	if complete {
		return &matcher{lit: []byte(lit)}, nil
	}
	m := &matcher{re: re}
	if lit != "" {
		m.prefix = []byte(lit)
	}
	return m, nil
}

func (m *matcher) match(line []byte) bool {
	if m.lit != nil {
		return bytes.Contains(line, m.lit)
	}
	if len(m.prefix) > 0 && !bytes.Contains(line, m.prefix) {
		return false
	}
	return m.re.Match(line)
}

type grepCand struct {
	seq  int
	path string
	rel  string
}

func grepFiles(ctx context.Context, fs workspace.FS, root, glob string, m *matcher, limit, contextLines int) ([]grepHit, bool, error) {
	if contextLines < 0 {
		contextLines = 0
	}
	if contextLines > 20 {
		contextLines = 20
	}
	base, err := fs.Resolve(root)
	if err != nil {
		return nil, false, err
	}
	var cands []grepCand
	err = fs.Walk(root, func(p string, isDir bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if isDir {
			return nil
		}
		rel, rerr := filepath.Rel(base, p)
		if rerr != nil {
			rel = p
		}
		rel = filepath.ToSlash(rel)
		if glob != "" && !matchGlob(glob, rel) {
			return nil
		}
		cands = append(cands, grepCand{seq: len(cands), path: p, rel: rel})
		return nil
	})
	if err != nil {
		return nil, false, err
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > len(cands) && len(cands) > 0 {
		workers = len(cands)
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()

	jobs := make(chan grepCand)
	var (
		mu      sync.Mutex
		hits    []grepHit
		scanErr error
		wg      sync.WaitGroup
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				if runCtx.Err() != nil {
					return
				}
				fileHits, err := scanGrepFile(runCtx, fs, job, m, contextLines)
				mu.Lock()
				if err != nil && scanErr == nil && runCtx.Err() == nil {
					scanErr = err
				}
				hits = append(hits, fileHits...)
				if len(hits) >= limit {
					stop()
				}
				mu.Unlock()
			}
		}()
	}
	stoppedEarly := false
	for i, c := range cands {
		if runCtx.Err() != nil {
			stoppedEarly = i < len(cands)
			break
		}
		select {
		case jobs <- c:
		case <-runCtx.Done():
			stoppedEarly = true
		}
		if stoppedEarly {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if scanErr != nil {
		return nil, false, scanErr
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].seq != hits[j].seq {
			return hits[i].seq < hits[j].seq
		}
		return hits[i].line < hits[j].line
	})
	truncated := stoppedEarly || len(hits) > limit
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, truncated, nil
}

func scanGrepFile(ctx context.Context, fs workspace.FS, job grepCand, m *matcher, contextLines int) ([]grepHit, error) {
	info, err := fs.Stat(job.path)
	if err != nil || info.IsDir() || info.Size() > maxGrepFileBytes {
		return nil, nil
	}
	f, err := fs.Open(job.path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()

	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, nil
	}
	head = head[:n]
	if isBinary(head) {
		return nil, nil
	}

	r := bufio.NewReader(io.MultiReader(bytes.NewReader(head), f))
	if contextLines <= 0 {
		var hits []grepHit
		lineNo := 0
		for {
			if err := ctx.Err(); err != nil {
				return hits, err
			}
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				lineNo++
				line = bytes.TrimSuffix(line, []byte{'\n'})
				line = bytes.TrimSuffix(line, []byte{'\r'})
				if m.match(line) {
					hits = append(hits, grepHit{
						seq:  job.seq,
						line: lineNo,
						text: fmt.Sprintf("%s:%d: %s", job.rel, lineNo, line),
					})
				}
			}
			if err == io.EOF {
				return hits, nil
			}
			if err != nil {
				return hits, nil
			}
		}
	}

	var (
		lines      [][]byte
		matchLines []int
	)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimSuffix(line, []byte{'\n'})
			line = bytes.TrimSuffix(line, []byte{'\r'})
			cp := append([]byte(nil), line...)
			lines = append(lines, cp)
			if m.match(cp) {
				matchLines = append(matchLines, len(lines)-1)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
	}
	if len(matchLines) == 0 {
		return nil, nil
	}

	matchSet := make(map[int]bool, len(matchLines))
	include := make(map[int]bool, len(matchLines)*(2*contextLines+1))
	for _, idx := range matchLines {
		matchSet[idx] = true
		lo := max(idx-contextLines, 0)
		hi := min(idx+contextLines, len(lines)-1)
		for k := lo; k <= hi; k++ {
			include[k] = true
		}
	}

	var hits []grepHit
	for idx := 0; idx < len(lines); idx++ {
		if !include[idx] {
			continue
		}
		var text string
		if matchSet[idx] {
			text = fmt.Sprintf("%s:%d: %s", job.rel, idx+1, lines[idx])
		} else {
			text = fmt.Sprintf("%s-%d- %s", job.rel, idx+1, lines[idx])
		}
		hits = append(hits, grepHit{
			seq:  job.seq,
			line: idx + 1,
			text: text,
		})
	}
	return hits, nil
}
