// Package javascript implements the methods for javascript coverage services.
package javascript

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/coverage"
	"go.uber.org/zap"
)

type Javascript struct {
	ctx      context.Context
	logger   *zap.Logger
	reportDB coverage.ReportDB
	cmd      string
}

func New(ctx context.Context, logger *zap.Logger, reportDB coverage.ReportDB, cmd string) *Javascript {
	return &Javascript{
		ctx:      ctx,
		logger:   logger,
		reportDB: reportDB,
		cmd:      cmd,
	}
}

func (j *Javascript) PreProcess(disableLineCoverage bool) (string, error) {
	cmd := exec.Command("nyc", "--version")
	err := cmd.Run()
	if err != nil {
		j.logger.Info("coverage tool not found, skipping coverage calculation. please install coverage tool using 'npm install -g nyc'")
		return j.cmd, err
	}
	nycCmd := "nyc --clean=$CLEAN "
	if disableLineCoverage {
		nycCmd += "--reporter=none "
	}
	return nycCmd + j.cmd, nil
}

type StartTy struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

type EndTy struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

type Loc struct {
	StartTy `json:"start"`
	EndTy   `json:"end"`
}

type Coverage map[string]struct {
	Path         string `json:"path"`
	StatementMap map[string]struct {
		StartTy `json:"start"`
		EndTy   `json:"end"`
	} `json:"statementMap"`
	FnMap map[string]struct {
		Name string `json:"name"`
		Decl struct {
			StartTy `json:"start"`
			EndTy   `json:"end"`
		} `json:"decl"`
		Loc  `json:"loc"`
		Line int `json:"line"`
	} `json:"fnMap"`
	BranchMap map[string]struct {
		Loc       `json:"loc"`
		Type      string `json:"type"`
		Locations []struct {
			StartTy `json:"start"`
			EndTy   `json:"end"`
		} `json:"locations"`
		Line int `json:"line"`
	} `json:"branchMap"`
	S              map[string]interface{} `json:"s"`
	F              map[string]interface{} `json:"f"`
	B              map[string]interface{} `json:"b"`
	CoverageSchema string                 `json:"_coverageSchema"`
	Hash           string                 `json:"hash"`
	ContentHash    string                 `json:"contentHash"`
}

func (j *Javascript) GetCoverage() (models.TestCoverage, error) {
	testCov := models.TestCoverage{
		FileCov:         make(map[string]string),
		TotalCov:        "",
		FileBranchCov:   make(map[string]string),
		FileFunctionCov: make(map[string]string),
	}

	coverageFilePaths, err := getCoverageFilePathsJavascript(filepath.Join(".", ".nyc_output", "processinfo"))
	if err != nil {
		return testCov, err
	}
	if len(coverageFilePaths) == 0 {
		return testCov, fmt.Errorf("no coverage files found")
	}

	// coverage is calculated as: (no of statements covered / total no of statements) * 100
	// no of statements covered is the no of entries in S which has a value greater than 0
	// Total no of statements is len of S

	type fileState struct {
		lines     map[string]bool   // statement id -> covered/not covered
		functions map[string]bool   // function id -> covered/not covered
		branches  map[string][]bool // branch id -> covered/not covered per branch path
	}
	files := make(map[string]*fileState)

	for _, coverageFilePath := range coverageFilePaths {

		coverageData, err := os.ReadFile(coverageFilePath)
		if err != nil {
			return testCov, err
		}
		var cov Coverage
		err = json.Unmarshal(coverageData, &cov)
		if err != nil {
			return testCov, err
		}

		for filename, file := range cov {
			state := files[filename]
			if state == nil {
				state = &fileState{
					lines:     make(map[string]bool),
					functions: make(map[string]bool),
					branches:  make(map[string][]bool),
				}
				files[filename] = state
			}
			for statement, isStatementCovered := range file.S {
				if _, ok := state.lines[statement]; !ok {
					state.lines[statement] = false
				}
				if isHit(isStatementCovered) {
					state.lines[statement] = true
				}
			}
			for function, hits := range file.F {
				if _, ok := state.functions[function]; !ok {
					state.functions[function] = false
				}
				if isHit(hits) {
					state.functions[function] = true
				}
			}
			for branch, paths := range file.B {
				hits := branchHits(paths)
				if len(hits) > len(state.branches[branch]) {
					grown := make([]bool, len(hits))
					copy(grown, state.branches[branch])
					state.branches[branch] = grown
				}
				for i, covered := range hits {
					state.branches[branch][i] = state.branches[branch][i] || covered
				}
			}
		}
	}

	totalLines := 0
	totalCoveredLines := 0
	totalFunctions := 0
	totalCoveredFunctions := 0
	totalBranches := 0
	totalCoveredBranches := 0
	for filename, state := range files {
		coveredLines := 0
		for _, isCovered := range state.lines {
			totalLines++
			if isCovered {
				totalCoveredLines++
				coveredLines++
			}
		}
		if len(state.lines) > 0 {
			testCov.FileCov[filename] = formatPercent(coveredLines, len(state.lines))
		}

		coveredFunctions := 0
		for _, isCovered := range state.functions {
			totalFunctions++
			if isCovered {
				totalCoveredFunctions++
				coveredFunctions++
			}
		}
		if len(state.functions) > 0 {
			testCov.FileFunctionCov[filename] = formatPercent(coveredFunctions, len(state.functions))
		}

		coveredBranches := 0
		branches := 0
		for _, paths := range state.branches {
			for _, isCovered := range paths {
				totalBranches++
				branches++
				if isCovered {
					totalCoveredBranches++
					coveredBranches++
				}
			}
		}
		if branches > 0 {
			testCov.FileBranchCov[filename] = formatPercent(coveredBranches, branches)
		}
	}

	if totalLines > 0 {
		testCov.TotalCov = formatPercent(totalCoveredLines, totalLines)
	}
	if totalFunctions > 0 {
		testCov.TotalFunctionCov = formatPercent(totalCoveredFunctions, totalFunctions)
	}
	if totalBranches > 0 {
		testCov.TotalBranchCov = formatPercent(totalCoveredBranches, totalBranches)
	}
	testCov.Loc = models.Loc{
		Total:   totalLines,
		Covered: totalCoveredLines,
	}
	return testCov, nil
}

func isHit(value interface{}) bool {
	switch v := value.(type) {
	case float64:
		return v > 0
	case int:
		return v > 0
	case bool:
		return v
	default:
		return false
	}
}

func branchHits(value interface{}) []bool {
	switch v := value.(type) {
	case []interface{}:
		hits := make([]bool, len(v))
		for i, hit := range v {
			hits[i] = isHit(hit)
		}
		return hits
	case float64, int, bool:
		return []bool{isHit(v)}
	default:
		return nil
	}
}

func formatPercent(covered, total int) string {
	if total <= 0 {
		return ""
	}
	return strconv.FormatFloat(float64(covered*100)/float64(total), 'f', 2, 64) + "%"
}

func (j *Javascript) AppendCoverage(coverage *models.TestCoverage, testRunID string) error {
	return j.reportDB.UpdateReport(j.ctx, testRunID, coverage)
}
