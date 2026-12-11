package dataprotect_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/hyperspike/gitdb/tools/gitdblint/dataprotect"
)

func TestAnalyzer(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), dataprotect.Analyzer, "a")
}
