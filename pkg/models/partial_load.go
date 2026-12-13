package models

import (
	"fmt"
	"strings"
)

// UnreadableTestCase describes one recorded test file in a test set that could
// not be parsed or decoded.
type UnreadableTestCase struct {
	Name string
	File string
	Err  error
}

// PartialTestLoadError is returned by testdb.GetTestCases when one or more
// test files in a test set failed to decode. Valid test cases from the same
// set are still returned alongside this error so a single unreadable file does
// not hide the rest of the test set, while callers still receive an explicit
// error and never silently drop the broken file(s).
type PartialTestLoadError struct {
	TestSetID string
	Files     []UnreadableTestCase
}

func (e *PartialTestLoadError) Error() string {
	if e == nil || len(e.Files) == 0 {
		return ""
	}
	parts := make([]string, 0, len(e.Files))
	for _, f := range e.Files {
		label := f.File
		if label == "" {
			label = f.Name
		}
		parts = append(parts, fmt.Sprintf("%s: %v", label, f.Err))
	}
	return fmt.Sprintf("failed to decode %d test case file(s) in %s (%s)", len(e.Files), e.TestSetID, strings.Join(parts, "; "))
}

func (e *PartialTestLoadError) Unwrap() []error {
	if e == nil {
		return nil
	}
	errs := make([]error, 0, len(e.Files))
	for _, f := range e.Files {
		if f.Err != nil {
			errs = append(errs, f.Err)
		}
	}
	return errs
}
