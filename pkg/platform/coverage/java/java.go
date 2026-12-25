// Package java implements the methods for java coverage services.
package java

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/coverage"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type Java struct {
	ctx             context.Context
	logger          *zap.Logger
	reportDB        coverage.ReportDB
	cmd             string
	jacocoAgentPath string
	executable      string
}

func New(ctx context.Context, logger *zap.Logger, reportDB coverage.ReportDB, cmd, jacocoAgentPath, executable string) *Java {
	return &Java{
		ctx:             ctx,
		logger:          logger,
		reportDB:        reportDB,
		cmd:             cmd,
		jacocoAgentPath: jacocoAgentPath,
		executable:      executable,
	}
}

func (j *Java) PreProcess(_ bool) (string, error) {
	// default location for jar of jacoco agent
	jacocoAgentPath := "~/.m2/repository/org/jacoco/org.jacoco.agent/0.8.13/org.jacoco.agent-0.8.13-runtime.jar"
	if j.jacocoAgentPath != "" {
		jacocoAgentPath = j.jacocoAgentPath
	}
	var err error
	jacocoAgentPath, err = utils.ExpandPath(jacocoAgentPath)
	if err == nil {
		isFileExist, err := utils.FileExists(jacocoAgentPath)
		if err == nil && isFileExist {
			j.cmd = buildJavaCoverageCmd(j.cmd, j.executable, jacocoAgentPath, runtime.GOOS)
		}
	}
	if err != nil {
		j.logger.Info("failed to find jacoco agent. If jacoco agent is present in a different path, please set it using --jacocoAgentPath")
		return j.cmd, err
	}
	// download jacoco cli
	jacocoPath, isTemp, err := prepareJacocoCacheDir(j.logger)
	if err != nil {
		j.logger.Warn("failed to prepare jacoco cache directory; skipping java coverage", zap.Error(err))
		return j.cmd, err
	}
	err = downloadAndExtractJaCoCoCli(j.ctx, j.logger, jacocoReleaseVersion, jacocoPath)
	if err != nil {
		if isTemp {
			cleanupTempJacocoCacheDir(jacocoPath)
		}
		j.logger.Warn("failed to prepare jacoco cli; skipping java coverage", zap.Error(err))
		return j.cmd, err
	}
	return j.cmd, nil
}

func buildJavaCoverageCmd(cmd, executable, jacocoAgentPath, goos string) string {
	var agentArg string
	if goos == "windows" {
		// On Windows, commands run via `cmd /C <userCmd>` without SysProcAttr.CmdLine,
		// so Go escapes embedded double quotes as `\"`, which java.exe parses as literal
		// quotes. Keep the argument unquoted on Windows to avoid breaking execution.
		agentArg = fmt.Sprintf("-javaagent:%s=destfile=target/${TESTSETID}.exec", jacocoAgentPath)
	} else {
		agentArg = fmt.Sprintf(`"-javaagent:%s=destfile=target/${TESTSETID}.exec"`, escapePOSIXDoubleQuote(jacocoAgentPath))
	}
	return strings.Replace(cmd, executable, fmt.Sprintf("%s %s", executable, agentArg), 1)
}

func escapePOSIXDoubleQuote(s string) string {
	return strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`$`, `\$`,
		"`", "\\`",
	).Replace(s)
}

func (j *Java) GetCoverage() (models.TestCoverage, error) {
	testCov := models.TestCoverage{
		FileCov:         make(map[string]string),
		TotalCov:        "",
		FileBranchCov:   make(map[string]string),
		FileFunctionCov: make(map[string]string),
	}

	// Define the path to the CSV file
	csvPath := filepath.Join("target", "site", "keployE2E", "e2e.csv")

	file, err := os.Open(csvPath)
	if err != nil {
		return testCov, fmt.Errorf("failed to open CSV file: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			utils.LogError(j.logger, err, "Error closing coverage csv file")
		}
	}()

	reader := csv.NewReader(file)
	records, err := reader.ReadAll()
	if err != nil {
		return testCov, fmt.Errorf("failed to read CSV file: %w", err)
	}

	var totalInstructions, coveredInstructions int
	var totalBranches, coveredBranches int
	var totalMethods, coveredMethods int

	// Skip header row and process each record
	for i, record := range records {
		if i == 0 {
			continue // Skip header
		}
		if len(record) < 13 {
			return testCov, fmt.Errorf("malformed JaCoCo CSV record: got %d columns, want at least 13", len(record))
		}

		// Parse instructions coverage data
		instructionsMissed, err := strconv.Atoi(record[3])
		if err != nil {
			return testCov, err
		}
		instructionsCovered, err := strconv.Atoi(record[4])
		if err != nil {
			return testCov, err
		}
		branchesMissed, err := strconv.Atoi(record[5])
		if err != nil {
			return testCov, err
		}
		branchesCovered, err := strconv.Atoi(record[6])
		if err != nil {
			return testCov, err
		}
		methodsMissed, err := strconv.Atoi(record[11])
		if err != nil {
			return testCov, err
		}
		methodsCovered, err := strconv.Atoi(record[12])
		if err != nil {
			return testCov, err
		}

		// Calculate total instructions and covered instructions
		totalInstructions += instructionsMissed + instructionsCovered
		coveredInstructions += instructionsCovered
		totalBranches += branchesMissed + branchesCovered
		coveredBranches += branchesCovered
		totalMethods += methodsMissed + methodsCovered
		coveredMethods += methodsCovered

		classPath := strings.ReplaceAll(record[1], ".", string(os.PathSeparator)) // Replace dots with path separator
		classKey := filepath.Join(classPath, record[2])                           // Use class path as key

		// Calculate coverage percentage for each class
		if instructionsCovered > 0 {
			coverage := float64(instructionsCovered) / float64(instructionsCovered+instructionsMissed) * 100
			testCov.FileCov[classKey] = fmt.Sprintf("%.2f%%", coverage)
		}
		if branchesMissed+branchesCovered > 0 {
			coverage := float64(branchesCovered) / float64(branchesMissed+branchesCovered) * 100
			testCov.FileBranchCov[classKey] = fmt.Sprintf("%.2f%%", coverage)
		}
		if methodsMissed+methodsCovered > 0 {
			coverage := float64(methodsCovered) / float64(methodsMissed+methodsCovered) * 100
			testCov.FileFunctionCov[classKey] = fmt.Sprintf("%.2f%%", coverage)
		}
	}
	if totalInstructions > 0 {
		totalCoverage := float64(coveredInstructions) / float64(totalInstructions) * 100
		testCov.TotalCov = fmt.Sprintf("%.2f%%", totalCoverage)
	}
	if totalBranches > 0 {
		totalCoverage := float64(coveredBranches) / float64(totalBranches) * 100
		testCov.TotalBranchCov = fmt.Sprintf("%.2f%%", totalCoverage)
	}
	if totalMethods > 0 {
		totalCoverage := float64(coveredMethods) / float64(totalMethods) * 100
		testCov.TotalFunctionCov = fmt.Sprintf("%.2f%%", totalCoverage)
	}

	testCov.Loc = models.Loc{
		Total:   totalInstructions,
		Covered: coveredInstructions,
	}

	return testCov, nil
}

func (j *Java) AppendCoverage(coverage *models.TestCoverage, testRunID string) error {
	return j.reportDB.UpdateReport(j.ctx, testRunID, coverage)
}
