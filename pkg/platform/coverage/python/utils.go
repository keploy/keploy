package python

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

// errNonStandaloneCoverageRC marks a .coveragerc path that is a symlink,
// hardlink, or non-regular file so callers can log a single clear warning.
var errNonStandaloneCoverageRC = errors.New("not a standalone regular file")

// afterVerifyPyCoverageHook is nil in production; unit tests set it to verify
// that the read and in-place rewrite operate on the same verified descriptor.
var afterVerifyPyCoverageHook func()

func createPyCoverageConfig(logger *zap.Logger) error {
	// Atomically create a new .coveragerc first so Chmod and ownership
	// handback apply only to files created by this call.
	created := false
	file, err := os.OpenFile(".coveragerc", os.O_RDWR|os.O_CREATE|os.O_EXCL|oNoFollow|oNonBlock, 0o644)
	if err == nil {
		created = true
	} else if os.IsExist(err) {
		// Open the pre-existing file once with O_RDWR|O_NOFOLLOW|O_NONBLOCK so
		// symlinks and FIFOs are refused without blocking and the read and
		// in-place rewrite operate on the same verified regular descriptor.
		file, err = os.OpenFile(".coveragerc", os.O_RDWR|oNoFollow|oNonBlock, 0o644)
		if err != nil {
			if isNonRegularOpenErr(err) {
				return fmt.Errorf(".coveragerc is %w: %w", errNonStandaloneCoverageRC, err)
			}
			return fmt.Errorf("failed to open existing .coveragerc file: %w", err)
		}
		fi, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			return fmt.Errorf("failed to stat existing .coveragerc file: %w", statErr)
		}
		if !fi.Mode().IsRegular() {
			_ = file.Close()
			return fmt.Errorf(".coveragerc is %w (mode %s)", errNonStandaloneCoverageRC, fi.Mode())
		}
		if linkErr := verifySingleLink(fi); linkErr != nil {
			_ = file.Close()
			return fmt.Errorf("%w: %w", errNonStandaloneCoverageRC, linkErr)
		}
	} else {
		return fmt.Errorf("failed to create .coveragerc file: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			utils.LogError(logger, err, "failed to close coveragerc file", zap.String("file", file.Name()))
		}
	}()

	if afterVerifyPyCoverageHook != nil {
		afterVerifyPyCoverageHook()
	}

	var existingConfig string
	if !created {
		const maxCoverageRCBytes = 1 << 20
		data, readErr := io.ReadAll(io.LimitReader(file, maxCoverageRCBytes+1))
		if readErr != nil {
			return fmt.Errorf("failed to read existing .coveragerc file: %w", readErr)
		}
		if len(data) > maxCoverageRCBytes {
			return fmt.Errorf(".coveragerc exceeds %d bytes", maxCoverageRCBytes)
		}
		existingConfig = string(data)
	}

	// Merge existing config with Keploy's required settings.
	mergedConfig := mergeCoverageConfig(existingConfig, logger)

	if created {
		// Explicit chmod so a non-root Python app can read a newly created
		// .coveragerc even when keploy runs under a restrictive umask (e.g.
		// 0077), and hand ownership back to SUDO_USER when invoked via sudo.
		if err := file.Chmod(0o644); err != nil {
			utils.LogError(logger, err, "failed to set permissions on .coveragerc file")
		}
		utils.RestoreFileOwnershipOf(logger, file, ".coveragerc")
	} else {
		if truncErr := file.Truncate(0); truncErr != nil {
			return fmt.Errorf("failed to truncate existing .coveragerc file: %w", truncErr)
		}
	}

	if _, err := file.WriteAt([]byte(mergedConfig), 0); err != nil {
		return fmt.Errorf("failed to write to .coveragerc file: %w", err)
	}

	logger.Debug("Configuration written to .coveragerc with preserved user settings")
	return nil
}

// mergeCoverageConfig merges existing configuration with Keploy's required settings
func mergeCoverageConfig(existingConfig string, logger *zap.Logger) string {
	// In the below config, in the concurrency section, we are setting the concurrency to multiprocessing and thread.
	// Where multiprocessing is for collecting coverage for processes spawned by the Python application,
	// and thread is for collecting coverage for the main thread.
	keploySettings := map[string]string{
		"sigterm":     "true",
		"concurrency": "multiprocessing, thread",
		"parallel":    "true",
		"data_file":   ".coverage.keploy",
	}

	// If no existing config, create with Keploy defaults
	if existingConfig == "" {
		logger.Info("No existing .coveragerc found, creating with Keploy defaults")
		return createDefaultKeployConfig(keploySettings)
	}

	logger.Info("Existing .coveragerc found, merging with Keploy settings")

	// Parse existing config and merge with Keploy settings
	return parseAndMergeConfig(existingConfig, keploySettings, logger)
}

// createDefaultKeployConfig creates a basic configuration with only Keploy requirements
func createDefaultKeployConfig(keploySettings map[string]string) string {
	config := "[run]\n"
	config += "omit =\n    /usr/*\n"
	// Add all Keploy settings since there are no existing settings to process
	emptyProcessedSettings := make(map[string]bool)
	settingLines := addMissingKeploySettings(keploySettings, emptyProcessedSettings)
	for _, line := range settingLines {
		config += line + "\n"
	}
	return config
}

// parseAndMergeConfig parses the existing config and merges it with Keploy settings
func parseAndMergeConfig(existingConfig string, keploySettings map[string]string, logger *zap.Logger) string {
	lines := strings.Split(existingConfig, "\n")
	var result []string
	var currentSection string
	runSectionFound := false
	runSectionProcessed := false
	processedSettings := make(map[string]bool) // Track which Keploy settings have been processed

	// configparser reads a non-blank line indented deeper than the option
	// line above it as more of that option's value, even when it looks like
	// a setting or a section header; blank and comment lines do not end a
	// value. A replaced setting's continuation lines are dropped,
	// or configparser would append them to Keploy's value.
	optionIndent := -1     // indent of the current option line, -1 when there is none
	droppingValue := false // whether the current option was replaced by Keploy's

	for _, line := range lines {
		trimmedLine := strings.TrimSpace(line)

		if trimmedLine == "" || strings.HasPrefix(trimmedLine, "#") || strings.HasPrefix(trimmedLine, ";") {
			result = append(result, line)
			continue
		}
		indent := indentWidth(line)
		if optionIndent >= 0 && indent > optionIndent {
			if !droppingValue {
				result = append(result, line)
			}
			continue
		}
		optionIndent, droppingValue = -1, false

		// Detect section headers
		if strings.HasPrefix(trimmedLine, "[") && strings.HasSuffix(trimmedLine, "]") {
			currentSection = trimmedLine
			if currentSection == "[run]" {
				runSectionFound = true
			} else if runSectionFound && !runSectionProcessed {
				// We're leaving the [run] section, add any missing Keploy settings
				result = append(result, addMissingKeploySettings(keploySettings, processedSettings)...)
				runSectionProcessed = true
				// An indented header would read as more of the last added value.
				line = trimmedLine
			}
			result = append(result, line)
			continue
		}

		// Process settings within [run] section
		if currentSection == "[run]" && trimmedLine != "" && !strings.HasPrefix(trimmedLine, "#") {
			settingName := extractSettingName(trimmedLine)

			// Check if this is a Keploy required setting
			if keployValue, isKeploySetting := keploySettings[settingName]; isKeploySetting {
				if settingName != "omit" {
					// Override with Keploy value, at the user's indent: at column 0 it
					// would make an indented option after it part of Keploy's value.
					lead := line[:len(line)-len(strings.TrimLeftFunc(line, unicode.IsSpace))]
					result = append(result, fmt.Sprintf("%s%s = %s", lead, settingName, keployValue))
					logger.Debug("Overriding setting with Keploy requirement", zap.String("setting", settingName), zap.String("value", keployValue))
					processedSettings[settingName] = true // Mark as processed
					optionIndent, droppingValue = indent, true
					continue
				}
			}
		}

		// Add the original line if not processed above
		optionIndent = indent
		result = append(result, line)
	}

	// If [run] section was found but not all Keploy settings were processed
	if runSectionFound && !runSectionProcessed {
		result = append(result, addMissingKeploySettings(keploySettings, processedSettings)...)
	}

	// If no [run] section was found, add it with Keploy settings
	if !runSectionFound {
		result = append([]string{"[run]"}, append(addMissingKeploySettings(keploySettings, processedSettings), result...)...)
	}

	return strings.Join(result, "\n")
}

// extractSettingName returns the option name of a configuration line as
// coverage.py's configparser reads it: everything before the first "=" or
// ":", trimmed and lowercased. Matching it that way lets a Keploy setting
// replace "parallel: True" or "Parallel = True" instead of adding a second
// one, which configparser rejects with DuplicateOptionError.
func extractSettingName(line string) string {
	if i := strings.IndexAny(line, "=:"); i >= 0 {
		line = line[:i]
	}
	return strings.ToLower(strings.TrimSpace(line))
}

// indentWidth counts the characters before the first non-space one, as
// configparser measures a line's indent.
func indentWidth(line string) int {
	i := strings.IndexFunc(line, func(r rune) bool { return !unicode.IsSpace(r) })
	if i < 0 {
		return 0
	}
	return utf8.RuneCountInString(line[:i])
}

// addMissingKeploySettings adds any Keploy settings that weren't found in the existing config
func addMissingKeploySettings(keploySettings map[string]string, processedSettings map[string]bool) []string {
	var result []string
	for key, value := range keploySettings {
		if !processedSettings[key] {
			result = append(result, fmt.Sprintf("%s = %s", key, value))
		}
	}
	return result
}
