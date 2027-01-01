// Package consumer is a package for consumer driven contract testing
package consumer

import (
	"fmt"
	"os"
	"sort"

	"github.com/fatih/color"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/tw"
	"go.keploy.io/server/v3/config"
	schemaMatcher "go.keploy.io/server/v3/pkg/matcher/schema"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

type consumer struct {
	logger *zap.Logger
	config *config.Config
}

// New creates a new instance of the consumer service
func New(logger *zap.Logger, config *config.Config) Service {
	return &consumer{
		logger: logger,
		config: config,
	}
}
func (s *consumer) ValidateSchema(testsMapping map[string]map[string]*models.OpenAPI, mocksMapping []models.MockMapping) error {

	// Retrieve mocks and calculate scores for each service
	scores, err := s.getMockScores(testsMapping, mocksMapping)
	if err != nil {
		return err
	}
	// Compare the scores and generate a summary
	summary, err := s.ValidateMockAgainstTests(scores, testsMapping)
	if err != nil {
		return err
	}
	// Print the summary
	generateSummaryTable(summary)

	return nil
}

// getMockScores retrieves mocks and compares them with test cases, calculating scores.
func (s *consumer) getMockScores(testsMapping map[string]map[string]*models.OpenAPI, mocksMapping []models.MockMapping) (map[string]map[string]map[string]models.SchemaInfo, error) {

	// Initialize a map to store the scores for each service, mock set, and mock.
	scores := make(map[string]map[string]map[string]models.SchemaInfo)

	for _, mapping := range mocksMapping {
		// Initialize the service entry in the scores map if it doesn't already exist.
		if scores[mapping.Service] == nil {
			scores[mapping.Service] = make(map[string]map[string]models.SchemaInfo)
		}
		// Initialize the mock set entry if it hasn't been initialized yet.
		if scores[mapping.Service][mapping.TestSetID] == nil {
			scores[mapping.Service][mapping.TestSetID] = make(map[string]models.SchemaInfo)
		}

		// Compare the mocks with test cases and calculate scores.
		// The result is stored in the scores map under the respective service and mock set ID.
		s.scoresForMocks(mapping.Mocks, scores[mapping.Service][mapping.TestSetID], testsMapping, mapping.TestSetID)

	}

	// Return the calculated scores.
	return scores, nil
}

// scoresForMocks compares mocks to test cases and assigns scores.
func (s *consumer) scoresForMocks(mocks []*models.OpenAPI, mockSet map[string]models.SchemaInfo, testsMapping map[string]map[string]*models.OpenAPI, mockSetID string) {
	// Ensure mockSet is initialized before assigning
	if mockSet == nil {
		mockSet = make(map[string]models.SchemaInfo)
	}
	// Loop through each mock in the provided list of mocks.
	for _, mock := range mocks {
		// Seed the mock at the matcher's "not a candidate" score, not at 0.
		// 0 is a score a candidate really earns: schemaSimilarity reports the
		// fraction of what the mock's response requires that the test provides,
		// so a test that shares the endpoint, the method, the parameters and the
		// request body but none of the response fields scores 0 - a contract
		// violation, and the one this command exists to report. Seeding 0 made
		// the `candidateScore > current` gate drop that candidate, leaving the
		// mock with no test set and no test name, which ValidateMockAgainstTests
		// then printed as MISSED and never explained with a diff.
		// 'mockSet' is a map where the key is the mock title and the value is the SchemaInfo structure containing score and data.
		mockSet[mock.Info.Title] = models.SchemaInfo{
			Score: schemaMatcher.NOTCANDIDATE,
			Data:  *mock, // Store the mock data here.
		}

		// Loop through each test set (testSetID) in the testsMapping.
		// testsMapping maps test set IDs to test case titles.
		for testSetID, tests := range testsMapping {
			// Loop through each test in the current test set.
			for _, test := range tests {
				// Call 'match2' to compare the mock with the current test.
				// This function returns a candidateScore (how well the mock matches the test) and a pass boolean.
				candidateScore, pass, err := schemaMatcher.Match(*mock, *test, testSetID, mockSetID, s.logger, models.IdentifyMode)
				// Handle any errors encountered during the comparison process.
				if err != nil {
					// Log the error and continue with the next iteration, skipping the current comparison.
					utils.LogError(s.logger, err, "Error in matching the two models")
					continue
				}

				// If the mock passed the comparison and the candidate score is greater than the current score:
				if pass && candidateScore > mockSet[mock.Info.Title].Score {
					// Update the mock's score and store the test case information in the mockSet.
					// This keeps track of the best matching test case for the current mock.
					mockSet[mock.Info.Title] = models.SchemaInfo{
						Service:   "",              // Optional: could store service info if needed.
						TestSetID: testSetID,       // Store the test set ID that provided the highest score.
						Name:      test.Info.Title, // Store the test case name (title).
						Score:     candidateScore,  // Update the score with the highest candidate score.
						Data:      *mock,           // Store the mock data.
					}
				}
			}
		}
	}
}

// ValidateMockAgainstTests compares mock results with test cases and generates a summary report
func (s *consumer) ValidateMockAgainstTests(scores map[string]map[string]map[string]models.SchemaInfo, testsMapping map[string]map[string]*models.OpenAPI) (models.Summary, error) {
	var summary models.Summary

	// Defining color schemes for success, failure, and other statuses
	notMatchedColor := color.New(color.FgHiRed).SprintFunc()
	missedColor := color.New(color.FgHiYellow).SprintFunc()
	successColor := color.New(color.FgHiGreen).SprintFunc()
	serviceColor := color.New(color.FgHiBlue).SprintFunc()

	// Loop through the services in the scores map
	// Each "service" represents a consumer service being validated
	services := make([]string, 0, len(scores))
	for service := range scores {
		services = append(services, service)
	}
	sort.Strings(services)

	for _, service := range services {
		mockSetIDs := scores[service]
		// Create a new service summary for each service
		var serviceSummary models.ServiceSummary
		serviceSummary.TestSets = make(map[string]models.Status)
		serviceSummary.Service = service // Store the service name

		// Output the beginning of the validation for the current service
		fmt.Println("==========================================")
		fmt.Print("Starting Validation for Consumer Service: ")
		fmt.Print(serviceColor(service)) // Print service name in blue
		fmt.Println(" ....")
		fmt.Println("==========================================")

		// Iterate over the mockSetIDs for each service (mock set contains multiple mocks)
		mockSetNames := make([]string, 0, len(mockSetIDs))
		for mockSetID := range mockSetIDs {
			mockSetNames = append(mockSetNames, mockSetID)
		}
		sort.Strings(mockSetNames)

		for _, mockSetID := range mockSetNames {
			mockTest := mockSetIDs[mockSetID]
			if _, ok := serviceSummary.TestSets[mockSetID]; !ok {
				// Initialize the Status struct if it doesn't already exist for the mockSetID
				serviceSummary.TestSets[mockSetID] = models.Status{}
			}

			// Iterate over each mock in the mockTest map
			mockNames := make([]string, 0, len(mockTest))
			for mockName := range mockTest {
				mockNames = append(mockNames, mockName)
			}
			sort.Strings(mockNames)

			for _, mockName := range mockNames {
				mockInfo := mockTest[mockName]

				// Print validation information only when a candidate test was
				// found. A score below 0 is the matcher's "not a candidate"
				// sentinel: there is no test/name pair to print.
				if mockInfo.Score >= 0 {
					fmt.Print("Validating '")
					fmt.Print(serviceColor(service)) // Print the service name in blue
					fmt.Printf("': (%s)/%s for (%s)/%s\n", mockSetID, mockInfo.Data.Info.Title, mockInfo.TestSetID, mockInfo.Name)

				}

				// Case 1: If the score is 1.0, the mock passed the validation
				if mockInfo.Score == 1.0 {
					// Retrieve the Status struct for the given mockSetID
					status := serviceSummary.TestSets[mockSetID]

					// Append the passed mock title
					status.Passed = append(status.Passed, mockInfo.Data.Info.Title)

					// Reassign the updated status back to the map
					serviceSummary.TestSets[mockSetID] = status
					serviceSummary.PassedCount++ // Increment the passed count

					// Print a success message in green
					fmt.Print("Contract check ")
					fmt.Print(successColor("passed")) // Print "passed" in green
					fmt.Printf(" for the test '%s' / mock '%s'\n", mockInfo.Name, mockInfo.Data.Info.Title)
					fmt.Println("--------------------------------------------------------------------")
					// Case 2: If the score is between 0 and 1.0, the mock failed the validation.
					// A score of exactly 0 belongs here too: the test reached the same
					// endpoint with the same request, yet provides none of the response
					// fields the mock requires. That is a failed contract check, not a
					// missing test, and it is the case the diff below is rendered for.
				} else if mockInfo.Score >= 0.0 {
					// Retrieve the Status struct for the given mockSetID
					status := serviceSummary.TestSets[mockSetID]

					// Append the failed mock title
					status.Failed = append(status.Failed, mockInfo.Data.Info.Title)

					// Reassign the updated status back to the map
					serviceSummary.TestSets[mockSetID] = status
					serviceSummary.FailedCount++ // Increment the failed count

					// Print a failure message in red
					fmt.Print("Contract check")
					fmt.Print(notMatchedColor(" failed")) // Print "failed" in red
					fmt.Printf(" for the test '%s' / mock '%s'\n", mockInfo.Name, mockInfo.Data.Info.Title)

					fmt.Println()

					// Additional information: Print consumer and current service comparison
					fmt.Printf("                                    Current %s   ||   Consumer %s\n", serviceColor(s.config.Contract.Mappings.Self), serviceColor(service))

					// Perform comparison between the mock and test case again
					test, ok := testsMapping[mockInfo.TestSetID][mockInfo.Name]
					if !ok || test == nil {
						// The verdict is already recorded above; only the diff
						// needs the test. Keep the mock FAILED rather than
						// dereferencing a missing test or dropping the report.
						utils.LogError(s.logger, fmt.Errorf("test %q not found in test set %q", mockInfo.Name, mockInfo.TestSetID), "Error in matching the two models")
						continue
					}
					if _, _, err := schemaMatcher.Match(mockInfo.Data, *test, mockInfo.TestSetID, mockSetID, s.logger, models.CompareMode); err != nil {
						// The mock is already counted as FAILED; the re-run only
						// renders the diff that explains it. A diff-render error
						// must not discard the summary for every other service,
						// so log it and keep the FAILED verdict without a diff.
						utils.LogError(s.logger, err, "Error in matching the two models")
					}

					// Case 3: A score below 0 is the matcher's "not a candidate"
					// sentinel: no recorded test reached this mock's endpoint at
					// all, so there was no matching test case found.
				} else {
					// Retrieve the Status struct for the given mockSetID
					status := serviceSummary.TestSets[mockSetID]

					// Append the missed mock title
					status.Missed = append(status.Missed, mockInfo.Data.Info.Title)

					// Reassign the updated status back to the map
					serviceSummary.TestSets[mockSetID] = status
					serviceSummary.MissedCount++ // Increment the missed count

					// Print a "missed" message in yellow
					fmt.Println(missedColor(fmt.Sprintf("No ideal test case found for the (%s)/'%s'", mockSetID, mockInfo.Data.Info.Title)))
					fmt.Println("--------------------------------------------------------------------")
				}
			}
		}

		// Append the completed service summary to the overall summary
		summary.ServicesSummary = append(summary.ServicesSummary, serviceSummary)
	}

	// Return the overall summary containing details of all services validated
	return summary, nil
}

func generateSummaryTable(summary models.Summary) {
	notMatchedColor := color.New(color.FgHiRed).SprintFunc()
	missedColor := color.New(color.FgHiYellow).SprintFunc()
	successColor := color.New(color.FgHiGreen).SprintFunc()
	serviceColor := color.New(color.FgHiBlue).SprintFunc()

	// Create a new tablewriter to format the output as a table
	table := tablewriter.NewTable(os.Stdout,
		tablewriter.WithRowAlignment(tw.AlignCenter),
		tablewriter.WithRowConfig(tw.CellConfig{Formatting: tw.CellFormatting{MergeMode: tw.MergeVertical}}),
	)

	// Set table headers
	table.Header([]string{"Consumer Service", "Consumer Service Test-set", "Mock-name", "Failed", "Passed", "Missed"})
	// Loop through each service summary to populate the table
	for idx, serviceSummary := range summary.ServicesSummary {
		failedCount := serviceSummary.FailedCount
		passedCount := serviceSummary.PassedCount
		missedCount := serviceSummary.MissedCount
		table.Append([]string{
			serviceColor(serviceSummary.Service),
			"",
			"",
			notMatchedColor(failedCount),
			successColor(passedCount),
			missedColor(missedCount),
		})
		for testSet, status := range serviceSummary.TestSets {
			for _, mock := range status.Failed {
				// Add rows for failed mocks
				table.Append([]string{
					"",
					testSet,
					notMatchedColor(mock),
					"",
					"", "",
				})
			}

			for _, mock := range status.Missed {
				table.Append([]string{
					"",
					testSet,
					missedColor(mock), "",
					"", "",
				})
			}
			table.Append([]string{
				"",
				"",
				"", "",
				"", "",
			})
		}
		// Add a blank line (or border) after each service
		if idx < len(summary.ServicesSummary)-1 {
			table.Append([]string{"----------------", "----------------", "----------------", "----------------", "----------------", "----------------"})
		}
	}

	// Render the table to stdout
	table.Render()
}
