package failpointname_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/hyperspike/gitdb/tools/gitdblint/failpointname"
)

func TestAnalyzer(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), failpointname.Analyzer, "github.com/hyperspike/gitdb/a")
}
