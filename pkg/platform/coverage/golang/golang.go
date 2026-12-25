// Package golang implements the methods for golang coverage services.
package golang

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/coverage"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type Golang struct {
	ctx                context.Context
	logger             *zap.Logger
	reportDB           coverage.ReportDB
	cmd                string
	coverageReportPath string
	commandType        string
}

func New(ctx context.Context, logger *zap.Logger, reportDB coverage.ReportDB, cmd, coverageReportPath, commandType string) *Golang {
	return &Golang{
		ctx:                ctx,
		logger:             logger,
		reportDB:           reportDB,
		cmd:                cmd,
		coverageReportPath: coverageReportPath,
		commandType:        commandType,
	}
}

func (g *Golang) PreProcess(_ bool) (string, error) {
	if !checkForCoverFlag(g.logger, g.cmd) {
		return g.cmd, errors.New("binary not coverable")
	}
	if utils.CmdType(g.commandType) == utils.Native {
		goCovPath, err := utils.SetCoveragePath(g.logger, g.coverageReportPath)
		if err != nil {
			g.logger.Debug("failed to set go coverage path", zap.Error(err))
			return g.cmd, err
		}
		err = os.Setenv("GOCOVERDIR", goCovPath)
		if err != nil {
			g.logger.Debug("failed to set GOCOVERDIR", zap.Error(err))
			return g.cmd, err
		}
	}
	return g.cmd, nil
}

func (g *Golang) GetCoverage() (models.TestCoverage, error) {
	testCov := models.TestCoverage{
		FileCov:         make(map[string]string),
		TotalCov:        "",
		FileBranchCov:   make(map[string]string),
		FileFunctionCov: make(map[string]string),
	}

	coverageDir := os.Getenv("GOCOVERDIR")

	f, err := os.Open(coverageDir)
	if err != nil {
		utils.LogError(g.logger, err, "failed to open coverage directory, skipping coverage calculation")
		return testCov, err
	}
	defer func() {
		if err := f.Close(); err != nil {
			utils.LogError(g.logger, err, "Error closing coverage directory, skipping coverage calculation")
		}
	}()

	_, err = f.Readdirnames(1) // Or f.Readdir(1)
	if err == io.EOF {
		utils.LogError(g.logger, err, fmt.Sprintf("no coverage files found in %s, skipping coverage calculation", coverageDir))
		return testCov, err
	}

	generateCovTxtCmd := exec.CommandContext(g.ctx, "go", "tool", "covdata", "textfmt", "-i="+os.Getenv("GOCOVERDIR"), "-o="+os.Getenv("GOCOVERDIR")+"/total-coverage.txt")
	_, err = generateCovTxtCmd.Output()
	if err != nil {
		return testCov, err
	}

	coveragePerFileTmp := make(map[string][]int) // filename -> [noOfLines, coveredLines]
	covdata, err := os.ReadFile(os.Getenv("GOCOVERDIR") + "/total-coverage.txt")
	if err != nil {
		return testCov, err
	}
	// a line is of the form: <filename>:<startLineRow>.<startLineCol>,<endLineRow>.<endLineCol> <noOfLines> <coveredOrNot>
	for idx, line := range strings.Split(string(covdata), "\n") {
		line = strings.TrimSpace(line)
		if strings.Split(line, ":")[0] == "mode" || line == "" {
			continue
		}
		lineFields := strings.Fields(line)
		malformedErrMsg := "go coverage file is malformed"
		if len(lineFields) == 3 {
			noOfLines, err := strconv.Atoi(lineFields[1])
			if err != nil {
				return testCov, err
			}
			coveredOrNot, err := strconv.Atoi(lineFields[2])
			if err != nil {
				return testCov, err
			}
			i := strings.Index(line, ":")
			var filename string
			if i > 0 {
				filename = line[:i]
			} else {
				return testCov, fmt.Errorf("%s at line %d", malformedErrMsg, idx)
			}

			if _, ok := coveragePerFileTmp[filename]; !ok {
				coveragePerFileTmp[filename] = make([]int, 2)
			}

			coveragePerFileTmp[filename][0] += noOfLines
			if coveredOrNot != 0 {
				coveragePerFileTmp[filename][1] += noOfLines
			}
		} else {
			return testCov, fmt.Errorf("%s at %d", malformedErrMsg, idx)
		}
	}

	totalLines := 0
	totalCoveredLines := 0
	for filename, lines := range coveragePerFileTmp {
		totalLines += lines[0]
		totalCoveredLines += lines[1]
		covPercentage := float64(lines[1]*100) / float64(lines[0])
		testCov.FileCov[filename] = strconv.FormatFloat(float64(covPercentage), 'f', 2, 64) + "%"
	}
	testCov.TotalCov = strconv.FormatFloat(float64(totalCoveredLines*100)/float64(totalLines), 'f', 2, 64) + "%"
	testCov.Loc = models.Loc{
		Total:   totalLines,
		Covered: totalCoveredLines,
	}

	funcCmd := exec.CommandContext(g.ctx, "go", "tool", "covdata", "func", "-i="+os.Getenv("GOCOVERDIR"))
	funcOutput, err := funcCmd.Output()
	if err != nil {
		g.logger.Debug("failed to calculate function coverage", zap.Error(err))
	} else {
		fileFunctions, totalFunctions, coveredFunctions := parseFuncCoverage(string(funcOutput))
		for filename, counts := range fileFunctions {
			if counts[0] > 0 {
				testCov.FileFunctionCov[filename] = strconv.FormatFloat(float64(counts[1]*100)/float64(counts[0]), 'f', 2, 64) + "%"
			}
		}
		if totalFunctions > 0 {
			testCov.TotalFunctionCov = strconv.FormatFloat(float64(coveredFunctions*100)/float64(totalFunctions), 'f', 2, 64) + "%"
		}
	}

	return testCov, nil
}

// parseFuncCoverage reads the output of `go tool covdata func`:
//
//	example.com/pkg/file.go:10:	Add		100.0%
//	total		(statements)	60.0%
//
// Each function counts as one, covered when any of its statements ran.
func parseFuncCoverage(output string) (map[string][2]int, int, int) {
	perFile := make(map[string][2]int) // filename -> [total functions, covered functions]
	total, covered := 0, 0
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "total\t") || line == "total" {
			continue
		}
		fields := strings.Split(line, "\t")
		nonEmpty := fields[:0]
		for _, field := range fields {
			if strings.TrimSpace(field) != "" {
				nonEmpty = append(nonEmpty, field)
			}
		}
		if len(nonEmpty) < 3 {
			continue
		}
		location := strings.TrimSpace(nonEmpty[0])
		location = strings.TrimSuffix(location, ":")
		sep := strings.LastIndex(location, ":")
		if sep <= 0 {
			continue
		}
		filename := location[:sep]
		percent, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(nonEmpty[len(nonEmpty)-1]), "%"), 64)
		if err != nil {
			continue
		}
		counts := perFile[filename]
		counts[0]++
		total++
		if percent > 0 {
			counts[1]++
			covered++
		}
		perFile[filename] = counts
	}
	return perFile, total, covered
}

func (g *Golang) AppendCoverage(coverage *models.TestCoverage, testRunID string) error {
	return g.reportDB.UpdateReport(g.ctx, testRunID, coverage)
}
