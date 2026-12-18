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

// expandJacocoCandidate is utils.ExpandPath, a var so tests can point
// the ~/.m2 probes at a temp home (getHomeDir reads the OS account, so
// HOME cannot be redirected from a test).
var expandJacocoCandidate = utils.ExpandPath

// resolveJacocoAgentPath picks the JaCoCo agent jar to instrument with:
// the explicit --jacocoAgentPath when set, else the first existing default
// in ~/.m2 (0.8.16 before 0.8.13, so Java 27 apps get a new-enough agent
// while existing 0.8.13-only installs keep working for older bytecode).
// It returns "" with no error when no candidate exists, matching the
// proceed-without-agent behaviour coverage has always had; a path that
// cannot be expanded is the only error.
func resolveJacocoAgentPath(override string) (string, error) {
	candidates := []string{override}
	if override == "" {
		candidates = candidates[:0]
		for _, version := range []string{"0.8.16", "0.8.13"} {
			candidates = append(candidates, fmt.Sprintf("~/.m2/repository/org/jacoco/org.jacoco.agent/%s/org.jacoco.agent-%s-runtime.jar", version, version))
		}
	}
	for _, candidate := range candidates {
		expanded, err := expandJacocoCandidate(candidate)
		if err != nil {
			return "", err
		}
		exists, err := utils.FileExists(expanded)
		if err != nil || !exists {
			continue
		}
		return expanded, nil
	}
	return "", nil
}

func (j *Java) PreProcess(_ bool) (string, error) {
	jacocoAgentPath, err := resolveJacocoAgentPath(j.jacocoAgentPath)
	if err != nil {
		j.logger.Info("failed to find jacoco agent. If jacoco agent is present in a different path, please set it using --jacocoAgentPath")
		return j.cmd, err
	}
	if jacocoAgentPath != "" {
		j.cmd = buildJavaCoverageCmd(j.cmd, j.executable, jacocoAgentPath, runtime.GOOS)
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
		FileCov:  make(map[string]string),
		TotalCov: "",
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

	// Skip header row and process each record
	for i, record := range records {
		if i == 0 {
			continue // Skip header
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

		// Calculate total instructions and covered instructions
		totalInstructions += instructionsMissed + instructionsCovered
		coveredInstructions += instructionsCovered

		// Calculate coverage percentage for each class
		if instructionsCovered > 0 {
			coverage := float64(instructionsCovered) / float64(instructionsCovered+instructionsMissed) * 100
			classPath := strings.ReplaceAll(record[1], ".", string(os.PathSeparator))              // Replace dots with path separator
			testCov.FileCov[filepath.Join(classPath, record[2])] = fmt.Sprintf("%.2f%%", coverage) // Use class path as key
		}
	}
	if totalInstructions > 0 {
		totalCoverage := float64(coveredInstructions) / float64(totalInstructions) * 100
		testCov.TotalCov = fmt.Sprintf("%.2f%%", totalCoverage)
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
