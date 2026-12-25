// Package contract provides the implementation of the contract service
package contract

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fatih/color"
	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/service/contract/consumer"
	"go.keploy.io/server/v3/pkg/service/contract/provider"
	"go.keploy.io/server/v3/utils"
	"go.keploy.io/server/v3/utils/linkout"

	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

// errUnsupportedMethod reports a request whose method models.PathItem cannot
// hold (only GET, POST, PUT, PATCH and DELETE). Callers in the schema
// generators treat it as a skip: warn and move on to the next request instead
// of aborting generation for the whole test set. Every other conversion
// error stays fatal.
var errUnsupportedMethod = errors.New("unsupported method")

// contractService implements the Service interface
type contract struct {
	logger    *zap.Logger
	testDB    TestDB
	mockDB    MockDB
	openAPIDB OpenAPIDB
	config    *config.Config
	consumer  consumer.Service
	provider  provider.Service
}

func New(logger *zap.Logger, testDB TestDB, mockDB MockDB, openAPIDB OpenAPIDB, config *config.Config) Service {
	return &contract{
		logger:    logger,
		testDB:    testDB,
		mockDB:    mockDB,
		openAPIDB: openAPIDB,
		config:    config,
		consumer:  consumer.New(logger, config),
		provider:  provider.New(logger, config),
	}
}

func (s *contract) HTTPDocToOpenAPI(logger *zap.Logger, custom models.HTTPDoc) (models.OpenAPI, error) {

	// Reject methods models.PathItem cannot hold before any body or URL
	// parsing. An unsupported method with a non-JSON body (e.g. an OPTIONS
	// response like "Allow: GET, POST") must be skipped as unsupported rather
	// than failing with a JSON decoding error and aborting generation.
	method := strings.ToUpper(string(custom.Spec.Request.Method))
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE":
	default:
		return models.OpenAPI{}, fmt.Errorf("%w: %q", errUnsupportedMethod, custom.Spec.Request.Method)
	}

	// Decode the response body (root may be an object or an array). Empty
	// bodies decode to an empty object so a body-less doc still serializes its
	// example as {} rather than null.
	responseBodyObject, err := decodeJSONBody(custom.Spec.Response.Body)
	if err != nil {
		return models.OpenAPI{}, err
	}

	// Build the response schema, supporting both object and array roots.
	var responseObjectProps map[string]map[string]interface{}
	if obj, ok := responseBodyObject.(map[string]interface{}); ok {
		responseObjectProps = ExtractVariableTypes(obj)
	}
	responseSchema := SchemaForBody(responseBodyObject, responseObjectProps)

	// Same for the request body.
	requestBodyObject, err := decodeJSONBody(custom.Spec.Request.Body)
	if err != nil {
		return models.OpenAPI{}, err
	}

	// Build the request schema, supporting both object and array roots.
	var requestObjectProps map[string]map[string]interface{}
	if obj, ok := requestBodyObject.(map[string]interface{}); ok {
		requestObjectProps = ExtractVariableTypes(obj)
	}
	requestSchema := SchemaForBody(requestBodyObject, requestObjectProps)

	// Generate response by status code
	byCode := GenerateResponse(Response{
		Code:    custom.Spec.Response.StatusCode,
		Message: custom.Spec.Response.StatusMessage,
		Schema:  responseSchema,
		Body:    responseBodyObject,
	})

	// Add parameters to the request
	parameters := GenerateHeader(custom.Spec.Request.Header)

	// Extract In Path parameters
	identifiers := ExtractIdentifiers(custom.Spec.Request.URL)
	// Generate Dummy Names for the identifiers
	dummyNames := GenerateDummyNamesForIdentifiers(identifiers)
	// Add In Path parameters to the parameters
	if len(identifiers) > 0 {
		parameters = AppendInParameters(parameters, dummyNames, "path")
	}
	// Extract Query parameters
	queryParams, err := ExtractQueryParams(custom.Spec.Request.URL)
	if err != nil {
		utils.LogError(logger, err, "failed to extract query parameters")
		return models.OpenAPI{}, err
	}
	// Add Query parameters to the parameters
	if len(queryParams) > 0 {
		parameters = AppendInParameters(parameters, queryParams, "query")
	}
	// Generate Operation ID
	operationID := generateUniqueID()
	if operationID == "" {
		err := fmt.Errorf("failed to generate unique ID")
		utils.LogError(logger, err, "failed to generate unique ID")
		return models.OpenAPI{}, err
	}
	// Determine if the request method is GET or POST
	var pathItem models.PathItem
	switch method {
	case "GET":
		pathItem = models.PathItem{
			Get: &models.Operation{
				Summary:     "Auto-generated operation",
				Description: "Auto-generated from custom format",
				OperationID: operationID,
				Parameters:  parameters,
				Responses:   byCode,
			},
		}
	case "POST":
		pathItem = models.PathItem{
			Post: &models.Operation{
				Summary:     "Auto-generated operation",
				Description: "Auto-generated from custom format",
				Parameters:  parameters,
				OperationID: operationID,
				RequestBody: &models.RequestBody{
					Content: map[string]models.MediaType{
						"application/json": {
							Schema:  requestSchema,
							Example: requestBodyObject,
						},
					},
				},
				Responses: byCode,
			},
		}
	case "PUT":
		pathItem.Put = &models.Operation{
			Summary:     "Update an employee by ID",
			Description: "Update an employee by ID",
			Parameters:  parameters,
			OperationID: operationID,
			RequestBody: &models.RequestBody{
				Content: map[string]models.MediaType{
					"application/json": {
						Schema:  requestSchema,
						Example: (requestBodyObject),
					},
				},
			},
			Responses: byCode,
		}
	case "PATCH":
		pathItem.Patch = &models.Operation{
			Summary:     "Auto-generated operation",
			Description: "Auto-generated from custom format",
			Parameters:  parameters,
			OperationID: operationID,
			RequestBody: &models.RequestBody{
				Content: map[string]models.MediaType{
					"application/json": {
						Schema:  requestSchema,
						Example: (requestBodyObject),
					},
				},
			},
			Responses: byCode,
		}
	case "DELETE":
		pathItem.Delete = &models.Operation{
			Summary:     "Delete an employee by ID",
			Description: "Delete an employee by ID",
			OperationID: operationID,
			Parameters:  parameters,
			Responses:   byCode,
		}
	default:
		return models.OpenAPI{}, fmt.Errorf("%w: %q", errUnsupportedMethod, custom.Spec.Request.Method)
	}

	// Extract the URL path
	parsedURL, hostName := ExtractURLPath(custom.Spec.Request.URL)
	if parsedURL == "" {
		utils.LogError(logger, err, "failed to extract URL path")
		return models.OpenAPI{}, err
	}
	// Replace numeric identifiers in the path with dummy names (if exists)
	parsedURL = ReplacePathIdentifiers(parsedURL, dummyNames)
	//If it's mock so there is no hostname so put it temp
	if hostName == "" {
		hostName = "temp"
	}
	// Convert to OpenAPI format
	openapi := models.OpenAPI{
		OpenAPI: "3.0.0",
		Info: models.Info{
			Title:       custom.Name,
			Version:     custom.Version,
			Description: custom.Kind,
		},
		Servers: []map[string]string{
			{
				"url": hostName,
			},
		},

		Paths: map[string]models.PathItem{
			parsedURL: pathItem,
		},
		Components: map[string]interface{}{},
	}

	return openapi, nil
}

// GenerateMocksSchemas generates mock schemas based on the provided services and mappings.
// writeSchema writes a schema file in dir, a folder of keploy's schema folder,
// inside the recording (s.config.Path).
func (s *contract) writeSchema(ctx context.Context, dir, name string, openapi models.OpenAPI, isAppend bool) error {
	return s.openAPIDB.WriteSchema(ctx, s.logger, s.config.Path, filepath.Join(s.config.Path, "schema", dir), name, openapi, isAppend)
}

func (s *contract) GenerateMocksSchemas(ctx context.Context, services []string, mappings map[string][]string) error {

	// Retrieve all test set IDs from the test database.
	testSetsIDs, err := s.testDB.GetAllTestSetIDs(ctx)
	if err != nil {
		// Log and return error if test set IDs retrieval fails.
		utils.LogError(s.logger, err, "failed to get test set IDs")
		return err
	}

	// If specific services are provided, ensure they exist in the mappings.
	if len(services) != 0 {
		for _, service := range services {
			if _, exists := mappings[service]; !exists {
				// Warn if the service is not found in the services mapping.
				s.logger.Debug("Service not found in services mapping, no contract generation", zap.String("service", service))
			}
		}
	}

	// Loop through each test set ID to process the HTTP mocks.
	for _, testSetID := range testSetsIDs {
		// Retrieve HTTP mocks for the test set from the mock database.
		httpMocks, err := s.mockDB.GetHTTPMocks(ctx, testSetID, s.config.Path, "mocks")
		if err != nil {
			// Log and return error if HTTP mock retrieval fails.
			utils.LogError(s.logger, err, "failed to get HTTP mocks", zap.String("testSetID", testSetID))
			return err
		}

		// Track duplicate mocks to avoid generating the same schema multiple times.
		var duplicateServices []string

		// Loop through each HTTP mock to generate OpenAPI documentation.
	mockLoop:
		for _, mock := range httpMocks {
			var isAppend bool // Flag to indicate whether to append to existing mocks.

			// Loop through services and their mappings to find the relevant mock.
			for service, serviceMappings := range mappings {
				// If a specific service list is provided, skip services not in the list.
				if !yaml.Contains(services, service) && len(services) != 0 {
					continue
				}

				var mappingFound bool // Flag to track if the mapping for the service is found.

				// Check if the mock's URL matches any service mapping.
				for _, mapping := range serviceMappings {
					if mapping == mock.Spec.Request.URL {

						// Convert the HTTP mock to OpenAPI documentation.
						openapi, err := s.HTTPDocToOpenAPI(s.logger, *mock)
						if errors.Is(err, errUnsupportedMethod) {
							s.logger.Warn("skipping mock with unsupported method", zap.String("mock", mock.Name), zap.String("service", service), zap.String("testSetID", testSetID), zap.String("method", string(mock.Spec.Request.Method)), zap.String("url", mock.Spec.Request.URL), zap.Error(err))
							continue mockLoop
						}
						if err != nil {
							utils.LogError(s.logger, err, "failed to convert the yaml file to openapi")
							return fmt.Errorf("failed to convert the yaml file to openapi")
						}

						// Check for duplicate services to append the mock to the existing mocks.yaml before.
						// Recorded only after a successful conversion, so a skipped
						// unsupported mock does not consume the service's first write.
						if yaml.Contains(duplicateServices, service) {
							isAppend = true
						} else {
							duplicateServices = append(duplicateServices, service)
						}

						// Validate the generated OpenAPI schema.
						err = validateSchema(openapi)
						if err != nil {
							utils.LogError(s.logger, err, "failed to validate the OpenAPI schema")
							return err
						}

						// Write the OpenAPI document to the specified directory.
						err = s.writeSchema(ctx, filepath.Join("mocks", service, testSetID), "mocks", openapi, isAppend)
						if err != nil {
							utils.LogError(s.logger, err, "failed to write the OpenAPI schema")
							return err
						}

						mappingFound = true // Mark the mapping as found.
						break
					}
				}

				// Break the outer loop if the relevant mapping is found.
				if mappingFound {
					break
				}
			}
		}
	}

	return nil // Return nil if the function completes successfully.
}

func (s *contract) GenerateTestsSchemas(ctx context.Context, selectedTests []string) error {
	testSetsIDs, err := s.testDB.GetAllTestSetIDs(ctx)
	if err != nil {
		utils.LogError(s.logger, err, "failed to get test set IDs")
		return err
	}

	for _, testSetID := range testSetsIDs {
		if !yaml.Contains(selectedTests, testSetID) && len(selectedTests) != 0 {
			continue
		}

		testCases, err := s.testDB.GetTestCases(ctx, testSetID)
		if err != nil {
			utils.LogError(s.logger, err, "failed to get test cases", zap.String("testSetID", testSetID))
			return err
		}
		for _, tc := range testCases {
			var httpSpec models.HTTPDoc
			httpSpec.Kind = string(tc.Kind)
			httpSpec.Name = tc.Name
			httpSpec.Spec.Request = tc.HTTPReq
			httpSpec.Spec.Response = tc.HTTPResp
			httpSpec.Version = string(tc.Version)

			openapi, err := s.HTTPDocToOpenAPI(s.logger, httpSpec)
			if errors.Is(err, errUnsupportedMethod) {
				s.logger.Warn("skipping test case with unsupported method", zap.String("testCase", tc.Name), zap.String("testSetID", testSetID), zap.String("method", string(tc.HTTPReq.Method)), zap.String("url", tc.HTTPReq.URL), zap.Error(err))
				continue
			}
			if err != nil {
				utils.LogError(s.logger, err, "failed to convert the yaml file to openapi")
				return fmt.Errorf("failed to convert the yaml file to openapi")
			}
			// Validate the OpenAPI document
			err = validateSchema(openapi)
			if err != nil {
				utils.LogError(s.logger, err, "failed to validate the OpenAPI schema")
				return err
			}
			// Save it using the OpenAPIDB
			err = s.writeSchema(ctx, filepath.Join("tests", testSetID), tc.Name, openapi, false)
			if err != nil {
				utils.LogError(s.logger, err, "failed to write the OpenAPI schema")
				return err
			}

		}

	}
	return nil
}

func (s *contract) Generate(ctx context.Context, checkConfig bool) error {
	if checkConfig && checkConfigFile(s.config.Contract.Mappings.ServicesMapping) != nil {
		utils.LogError(s.logger, fmt.Errorf("unable to find services mappings in the config file"), "Unable to find services mappings in the config file")
		return fmt.Errorf("unable to find services mappings in the config file")
	}

	mappings := s.config.Contract.Mappings.ServicesMapping
	serviceColor := color.New(color.FgYellow).SprintFunc()
	fmt.Println(serviceColor("=========================================="))
	fmt.Println(serviceColor(fmt.Sprintf("Starting Generating OpenAPI Schemas for Current Service: %s ....", s.config.Contract.Mappings.Self)))
	fmt.Println(serviceColor("=========================================="))

	err := s.GenerateTestsSchemas(ctx, s.config.Contract.Tests)
	if err != nil {
		utils.LogError(s.logger, err, "failed to generate tests schemas")
		return err
	}
	err = s.GenerateMocksSchemas(ctx, s.config.Contract.Services, mappings)
	if err != nil {
		utils.LogError(s.logger, err, "failed to generate mocks schemas")
		return err
	}
	if err := saveServiceMappings(s.config.Contract.Mappings, s.config.Path, filepath.Join(s.config.Path, "schema")); err != nil {
		utils.LogError(s.logger, err, "failed to save service mappings")
		return err
	}

	return nil
}

func (s *contract) GenerateFromTests(ctx context.Context) error {
	keployPath := filepath.Join(s.config.Path, "keploy")
	if filepath.Base(filepath.Clean(s.config.Path)) == "keploy" {
		keployPath = s.config.Path
	}
	originalPath := s.config.Path

	s.testDB.ChangePath(keployPath)
	defer s.testDB.ChangePath(originalPath)

	testSetIDs, err := s.testDB.GetAllTestSetIDs(ctx)
	if err != nil {
		utils.LogError(s.logger, err, "failed to get test set IDs from keploy directory", zap.String("path", keployPath), zap.String("hint", "verify that --path points to a directory containing keploy/<test-set>/tests/*.yaml files"))
		return err
	}

	// Honor --tests as a test-set filter so the flag has an observable effect
	// on inference output; without this it is silently ignored.
	if selected := s.config.Contract.Tests; len(selected) > 0 {
		allowed := make(map[string]struct{}, len(selected))
		for _, id := range selected {
			allowed[id] = struct{}{}
		}
		filtered := make([]string, 0, len(testSetIDs))
		for _, id := range testSetIDs {
			if _, ok := allowed[id]; ok {
				filtered = append(filtered, id)
			}
		}
		if len(filtered) == 0 {
			utils.LogError(s.logger, nil, "no recorded test sets match the --tests filter", zap.Strings("requested", selected), zap.Strings("available", testSetIDs))
			return fmt.Errorf("no recorded test sets match the --tests filter")
		}
		testSetIDs = filtered
	}
	sort.Strings(testSetIDs)

	testCases := make([]models.TestCase, 0)
	for _, testSetID := range testSetIDs {
		tcs, err := s.testDB.GetTestCases(ctx, testSetID)
		if err != nil {
			utils.LogError(s.logger, err, "failed to get test cases", zap.String("testSetID", testSetID), zap.String("path", keployPath), zap.String("hint", "ensure the test set directory contains valid YAML test case files"))
			return err
		}
		for _, tc := range tcs {
			if tc == nil {
				continue
			}
			// A request body over 1 MB is kept in a file apart from its test
			// case, under assets/ (BodyRef). It is read only inside the
			// recording, keployPath: a path that leads out of it, by "..", as an
			// absolute path or through a symbolic link, is refused. A body that
			// is refused or cannot be read is reported, and the contract
			// describes that request without its body.
			if tc.HTTPReq.Body == "" && tc.HTTPReq.BodyRef.Path != "" {
				if data, err := pkg.ReadRecordingFile(keployPath, tc.HTTPReq.BodyRef.Path); err != nil {
					s.logger.Warn("could not read the request body kept apart from the test case; the contract describes that request without its body", zap.String("testSetID", testSetID), zap.String("testCase", tc.Name), zap.Error(err), zap.String("hint", "BodyRef.Path must name a readable file inside the keploy directory, such as <test-set>/assets/<test-case>/body.txt"))
				} else {
					tc.HTTPReq.Body = string(data)
					s.logger.Debug("hydrated request body from BodyRef", zap.String("bodyRefPath", tc.HTTPReq.BodyRef.Path), zap.Int64("size", tc.HTTPReq.BodyRef.Size))
				}
			}
			testCases = append(testCases, *tc)
		}
	}

	inferred, err := InferSchema(testCases)
	if err != nil {
		utils.LogError(s.logger, utils.WithholdInput(err), "failed to infer OpenAPI schema from test cases")
		return err
	}

	if err := inferred.Validate(ctx); err != nil {
		utils.LogError(s.logger, err, "inferred OpenAPI schema validation failed")
		return err
	}

	data, err := yamlLib.Marshal(inferred)
	if err != nil {
		utils.LogError(s.logger, err, "failed to marshal inferred OpenAPI schema")
		return err
	}

	// The keploy folder is made, if it is not there, and opened from the
	// project in one pass, and the contract is written in the folder that was
	// checked: a link on the way, or a contract.yaml, that leads out of the
	// recording is refused, and nothing is made or written where it leads.
	root, err := utils.MkdirOpenRecordingDir(keployPath, 0o755)
	if err != nil {
		utils.LogError(s.logger, err, "failed to create keploy directory", zap.String("path", keployPath))
		return err
	}
	defer func() { _ = root.Close() }()

	outputPath := filepath.Join(keployPath, "contract.yaml")
	if err := root.WriteFile("contract.yaml", data, 0o644); err != nil {
		refused := fmt.Sprintf("the contract %q is written only inside its recording %q", "contract.yaml", keployPath)
		if out := linkout.Explain(root, keployPath, "contract.yaml", refused, err); out != nil {
			err = out
		} else {
			err = fmt.Errorf("%s: %w", refused, err)
		}
		utils.LogError(s.logger, err, "failed to write inferred OpenAPI schema", zap.String("path", outputPath))
		return err
	}

	s.logger.Info("Inferred OpenAPI contract generated", zap.String("path", outputPath))
	return nil
}

func (s *contract) DownloadTests(_ string) error {

	targetPath := "./Download/Tests"
	if err := yaml.CreateDir(targetPath, s.logger); err != nil {
		utils.LogError(s.logger, err, "failed to create directory", zap.String("directory", targetPath))
		return err
	}

	cprFolder, err := filepath.Abs("../VirtualCPR")
	if err != nil {
		utils.LogError(s.logger, err, "failed to get absolute path", zap.String("path", "../VirtualCPR"))
		return err
	}

	// Loop through the services in the mappings in the config file
	for service := range s.config.Contract.Mappings.ServicesMapping {
		if err := oneFolderName("a service in the contract's mappings", service); err != nil {
			utils.LogError(s.logger, err, "failed to download the service's tests")
			return err
		}
		// Fetch the tests of those services from virtual cpr. Everything is
		// read inside the service's checkout (yaml.CopyDir).
		checkout := filepath.Join(cprFolder, service)
		testsPath := filepath.Join(checkout, "keploy", "schema", "tests")
		// Copy this dir to the target path
		serviceFolder := filepath.Join(targetPath, service)
		if err := yaml.CopyDir(checkout, testsPath, targetPath, serviceFolder, false, s.logger); err != nil {
			utils.LogError(s.logger, err, "failed to copy directory", zap.String("directory", testsPath))
			return err
		}
		s.logger.Info("Service's tests (contracts) downloaded", zap.String("service", service))
		// Copy the Keploy version (HTTP) tests
		keployTestsPath := filepath.Join(cprFolder, service, "keploy")
		// The service's test sets: a folder, or a link to one (setDirs).
		testSetIDs, err := setDirs(keployTestsPath, namedLikeATestSet)
		if err != nil {
			utils.LogError(s.logger, err, "failed to list directory", zap.String("directory", keployTestsPath))
			return err
		}
		for _, testSetID := range testSetIDs {
			// Copy the directory to the target path
			if err := yaml.CopyDir(checkout, filepath.Join(keployTestsPath, testSetID, "tests"), targetPath, filepath.Join(serviceFolder, "schema", testSetID), false, s.logger); err != nil {
				utils.LogError(s.logger, err, "failed to copy directory", zap.String("directory", filepath.Join(keployTestsPath, testSetID, "tests")))
				return err
			}
			s.logger.Info("Service's HTTP tests downloaded", zap.String("service", service), zap.String("tests", testSetID))

		}

	}
	return nil
}

// DownloadMocks downloads the mocks for a specific service and stores them in the target path.
// The mocks are extracted from the VirtualCPR folder and saved in the "Download/Mocks" directory.
func (s *contract) DownloadMocks(ctx context.Context, _ string) error {
	// Set the target path where the downloaded mocks will be stored
	targetPath := "./Download/Mocks"

	// Create the target directory if it doesn't already exist
	if err := yaml.CreateDir(targetPath, s.logger); err != nil {
		utils.LogError(s.logger, err, "failed to create directory", zap.String("directory", targetPath))
		return err
	}

	// Get the absolute path to the VirtualCPR folder
	cprFolder, err := filepath.Abs("../VirtualCPR")
	if err != nil {
		utils.LogError(s.logger, err, "failed to get absolute path", zap.String("path", "../VirtualCPR"))
		return err
	}

	// The services in the VirtualCPR folder: a folder, or a link to one
	// (setDirs).
	entries, err := setDirs(cprFolder, nil)
	if err != nil {
		utils.LogError(s.logger, err, "failed to list directory", zap.String("directory", cprFolder))
		return err
	}

	// Loop through each service in the VirtualCPR folder
	for _, entry := range entries {
		// Extract the name of the current service (the one being processed)
		var self = s.config.Contract.Mappings.Self
		var schemaConfigMappings config.Mappings

		// Construct the path to the schema configuration file for the
		// current service. Everything from the service's checkout is read
		// inside it.
		checkout := filepath.Join(cprFolder, entry)
		configFilePath := filepath.Join(checkout, "keploy", "schema")

		// Read the schema configuration YAML schemaConfigMappings
		data, err := yaml.ReadRecordingFileF(ctx, s.logger, checkout, configFilePath, "serviceMappings", yaml.FormatYAML)
		if err == nil {
			err = yamlLib.Unmarshal(data, &schemaConfigMappings)
		}
		if err != nil {
			utils.LogError(s.logger, err, "failed to read the schema configuration file", zap.String("file", "serviceMappings"))
			return err
		}

		// Check if the current service exists in the service mapping from the schema configuration
		serviceFound := false
		if _, exists := schemaConfigMappings.ServicesMapping[self]; exists {
			serviceFound = true
		}

		// If the service is not found in the mapping, skip to the next service
		if !serviceFound {
			continue
		}

		// Create a directory for the current service inside the target path.
		// Its name comes from the other service's serviceMappings.yaml, a
		// file of its repository: it names one folder, or nothing is written.
		if err := oneFolderName(fmt.Sprintf("self in %s's serviceMappings.yaml", entry), schemaConfigMappings.Self); err != nil {
			utils.LogError(s.logger, err, "failed to download the service's mocks")
			return err
		}
		serviceFolder := filepath.Join(targetPath, schemaConfigMappings.Self)
		if err := yaml.CreateDir(serviceFolder, s.logger); err != nil {
			utils.LogError(s.logger, err, "failed to create directory", zap.String("directory", serviceFolder))
			return err
		}

		// Construct the path to the mock files for the current service
		mocksSourcePath := filepath.Join(cprFolder, entry, "keploy", "schema", "mocks", self)

		// Log and display the start of the mock download process for the service
		serviceColor := color.New(color.FgYellow).SprintFunc()
		fmt.Println(serviceColor("=========================================="))
		fmt.Println(serviceColor(fmt.Sprintf("Starting Downloading Mocks for Service: %s ....", entry)))
		fmt.Println(serviceColor("=========================================="))

		// Copy the mock files from the source directory to the target directory
		if err := yaml.CopyDir(checkout, mocksSourcePath, targetPath, serviceFolder, true, s.logger); err != nil {
			utils.LogError(s.logger, err, "failed to copy directory", zap.String("directory", mocksSourcePath))
			return err
		}

		// Log that the mocks for the service have been downloaded
		s.logger.Info("Service's schema mocks contracts downloaded", zap.String("service", entry), zap.String("mocks", mocksSourcePath))

		// Move the Keploy version-specific mocks: the test sets in the
		// service's "keploy" folder, each a folder, or a link to one, named
		// like a test set (setDirs).
		serviceKeploy := filepath.Join(checkout, "keploy")
		mocksFolders, err := setDirs(serviceKeploy, namedLikeATestSet)
		if err != nil {
			utils.LogError(s.logger, err, "failed to list directory", zap.String("directory", serviceKeploy))
			return err
		}

		// Loop through each test set inside the "keploy" folder
		for _, mockFolder := range mocksFolders {
			// Retrieve the HTTP mocks from the mock database for the current test set
			httpMocks, err := s.mockDB.GetHTTPMocks(ctx, mockFolder, filepath.Join(cprFolder, entry, "keploy"), "mocks")
			if err != nil {
				utils.LogError(s.logger, err, "failed to get HTTP mocks", zap.String("testSetID", mockFolder), zap.Error(err))
				return err
			}

			// Filter the HTTP mocks based on the service URL mappings
			var filteredMocks []*models.HTTPDoc
			for _, mock := range httpMocks {
				for _, service := range schemaConfigMappings.ServicesMapping[self] {
					// Add the mock to the filtered list if the service URL matches
					if service == mock.Spec.Request.URL {
						filteredMocks = append(filteredMocks, mock)
						break
					}
				}
			}

			// Write the filtered mocks to the appropriate folder
			var initialMock = true
			for _, mock := range filteredMocks {
				// Marshal the mock data to YAML format
				mockYAML, err := yamlLib.Marshal(mock)
				if err != nil {
					utils.LogError(s.logger, err, "failed to marshal mock data", zap.String("mock", mock.Name))
					return err
				}

				// Write the mock YAML file to the target service folder
				err = yaml.WriteFile(ctx, s.logger, filepath.Join(serviceFolder, mockFolder), "mocks", mockYAML, !initialMock)
				if err != nil {
					utils.LogError(s.logger, err, "failed to write mock file", zap.String("service", entry), zap.String("testSetID", mockFolder))
					return err
				}

				// Ensure only the first file is marked as the initial mock
				if initialMock {
					initialMock = false
				}
			}

			// Log that the HTTP mocks for the service have been downloaded
			s.logger.Info("Service's HTTP mocks contracts downloaded", zap.String("service", entry), zap.String("mocks", mockFolder))
		}
	}

	// Return nil to indicate success
	return nil
}

func (s *contract) Download(ctx context.Context, checkConfig bool) error {

	if checkConfig && checkConfigFile(s.config.Contract.Mappings.ServicesMapping) != nil {
		utils.LogError(s.logger, fmt.Errorf("unable to find services mappings in the config file"), "Unable to find services mappings in the config file")
		return fmt.Errorf("unable to find services mappings in the config file")
	}
	path := s.config.Contract.Path
	// Validate the path
	path, err := yaml.ValidatePath(path)
	if err != nil {
		utils.LogError(s.logger, err, "failed to validate path")
		return fmt.Errorf("error in validating path")
	}
	driven := s.config.Contract.Driven
	if driven == models.ProviderMode.String() {
		err = s.DownloadTests(path)
		if err != nil {
			utils.LogError(s.logger, err, "failed to download tests")
			return err
		}

	} else if driven == models.ConsumerMode.String() {
		err = s.DownloadMocks(ctx, path)
		if err != nil {
			utils.LogError(s.logger, err, "failed to download mocks")
			return err
		}

	}

	return nil
}

func (s *contract) Validate(ctx context.Context) error {
	if s.config.Contract.Mappings.Self == "" {
		utils.LogError(s.logger, fmt.Errorf("self service is not defined in the config file"), "Self service is not defined in the config file")
		return fmt.Errorf("self service is not defined in the config file")
	}

	if s.config.Contract.Generate {
		err := s.Generate(ctx, false)
		if err != nil {
			utils.LogError(s.logger, err, "failed to generate contract")
			return err
		}
	}
	if s.config.Contract.Download {
		err := s.Download(ctx, false)
		if err != nil {
			utils.LogError(s.logger, err, "failed to download contract")
			return err
		}
	}
	if s.config.Contract.Driven == models.ConsumerMode.String() {

		// Retrieve tests from the schema folder
		testsMapping, err := s.GetAllTestsSchema(ctx)
		if err != nil {
			utils.LogError(s.logger, err, "failed to get tests from schema")
			return err
		}
		// Retrieve mocks of each service from the download folder
		mocksSchemasDownloaded, err := s.GetAllDownloadedMocksSchemas(ctx)
		if err != nil {
			utils.LogError(s.logger, err, "failed to get downloaded mocks schemas")
			return err
		}
		err = s.consumer.ValidateSchema(testsMapping, mocksSchemasDownloaded)
		if err != nil {
			utils.LogError(s.logger, err, "failed to validate schema")
			return err
		}
	} else if s.config.Contract.Driven == models.ProviderMode.String() {
		err := s.provider.ValidateSchema(ctx)
		if err != nil {
			utils.LogError(s.logger, err, "failed to validate schema")
			return err
		}
		fmt.Println("Provider driven validation is not implemented yet")
	}

	return nil
}
