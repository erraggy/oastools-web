package api

import (
	"errors"
	"fmt"

	"github.com/erraggy/oastools/oaserrors"
	"github.com/erraggy/oastools/parser"
)

// Limits on what one request may hold. The oastools defaults suit a machine of
// one's own, while this site serves several visitors at once from one small
// instance, so each handler passes these instead.
const (
	// maxListed is how many entries one list of a result holds: errors,
	// warnings, conversion notes or fixes. The rest are counted.
	maxListed = 1000
	// maxListedBytes is about how much text the entries of one list hold.
	maxListedBytes = 1 << 20
	// maxConvertedBytes is about how large a converted document may be.
	maxConvertedBytes = 16 << 20
	// maxGeneratedBytes is how much code may be generated from one document.
	// The page shows at most maxShownBytes of it.
	maxGeneratedBytes = 8 << 20
	// maxPathBytes is how much path text each walk of the explorer keeps.
	maxPathBytes = 8 << 20
)

// shownLines collects the lines of a list this site builds itself, held to the
// limits the library's own lists are given. The first lines are kept and the
// rest are counted.
type shownLines struct {
	lines   []string
	bytes   int
	omitted int
}

// add keeps the line, or counts it once the list is full.
func (s *shownLines) add(line string) {
	if s.omitted > 0 || len(s.lines) >= maxListed || s.bytes >= maxListedBytes {
		s.omitted++
		return
	}
	s.lines = append(s.lines, line)
	s.bytes += len(line)
}

// parseErrorLines returns the messages of a parse's errors, in the order they
// were reported. When the parser left some out, its last entry only says how
// many: that entry is counted as the errors it stands for.
//
// When one line alone would be left out it is listed, since a line saying so
// takes the same room. It may be the parser's own count of the values of the
// wrong type it did not list.
func parseErrorLines(errs []error) shownLines {
	var shown shownLines
	left, last := 0, ""
	for _, err := range errs {
		if omitted, ok := errors.AsType[*parser.OmittedStructureErrors](err); ok {
			left += omitted.Total
			continue
		}
		last = err.Error()
		shown.add(last)
	}
	if shown.omitted == 1 {
		shown.lines, shown.omitted = append(shown.lines, last), 0
	}
	shown.omitted += left
	return shown
}

// notListed is the line that ends a list some entries were left out of.
func notListed(omitted int) string {
	return fmt.Sprintf("... and %d more, not listed", omitted)
}

// refusalMessage words an operation's error for the page. The library explains
// a limit to a Go program, which can raise it. A visitor cannot, so for one
// the message is that the document is too large for this site, with the CLI
// command that has no such limit. Any other error keeps the library's words
// after the given prefix.
func refusalMessage(prefix string, err error, command string) string {
	if errors.Is(err, oaserrors.ErrResourceLimit) {
		return fmt.Sprintf("This document is too large for this demo. For large documents, run %q locally with the oastools CLI", "oastools "+command)
	}
	return fmt.Sprintf("%s: %v", prefix, err)
}
