// Package postmanimport implements the import of a Postman collection to Keploy tests.
package postmanimport

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.keploy.io/server/v3/pkg"
	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/utils"
	"go.uber.org/zap"
)

const (
	postmanSchemaVersion = "https://schema.getpostman.com/json/collection/v2.0.0/collection.json"
	testSetNamePrefix    = "test-set-"
)

type PostmanImporter struct {
	logger    *zap.Logger
	ctx       context.Context
	toCapture bool
	Format    yaml.Format
}

func NewPostmanImporter(ctx context.Context, logger *zap.Logger) *PostmanImporter {
	return &PostmanImporter{
		logger:    logger,
		ctx:       ctx,
		toCapture: true,
		Format:    yaml.FormatYAML,
	}
}

func NewPostmanImporterWithFormat(ctx context.Context, logger *zap.Logger, format yaml.Format) *PostmanImporter {
	return &PostmanImporter{
		logger:    logger,
		ctx:       ctx,
		toCapture: true,
		Format:    format,
	}
}

func (pi *PostmanImporter) Import(collectionPath, basePath string) error {
	if err := pi.validateCollectionPath(collectionPath); err != nil {
		return err
	}

	collectionBytes, err := os.ReadFile(collectionPath)
	if err != nil {
		return fmt.Errorf("failed to read Postman collection file: %w", err)
	}

	postmanCollection, err := pi.parsePostmanCollection(collectionBytes)
	if err != nil {
		return err
	}

	pi.validatePostmanSchema(postmanCollection.Info.Schema)

	if err := validateCollectionTestSetNames(postmanCollection); err != nil {
		return err
	}

	globalVariables := pi.extractGlobalVariables(postmanCollection.Variables)

	// Check for empty responses if basePath is not provided
	emptyResponsesExist := pi.scanForEmptyResponses(postmanCollection)
	if emptyResponsesExist {
		capture, err := pi.promptUserForCapture()
		if err != nil {
			return err
		}
		if !capture {
			pi.toCapture = false
			pi.logger.Info("Few test cases will be skipped as responses are missing from the collection")
		}
	}

	if err := pi.importTestSets(postmanCollection, globalVariables, basePath); err != nil {
		return err
	}

	pi.logger.Info("✅ Postman Collection Successfully Imported To Keploy Tests 🎉")
	return nil
}

func (pi *PostmanImporter) validateCollectionPath(path string) error {
	if path == "" {
		return fmt.Errorf("path to Postman collection cannot be empty")
	}

	if !strings.HasSuffix(path, ".json") {
		return fmt.Errorf("invalid file type: expected .json Postman collection")
	}

	return nil
}

func (pi *PostmanImporter) parsePostmanCollection(collectionBytes []byte) (*PostmanCollectionStruct, error) {
	var postmanCollection PostmanCollectionStruct
	if err := json.Unmarshal(collectionBytes, &postmanCollection); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Postman collection JSON: %w", err)
	}
	return &postmanCollection, nil
}

func (pi *PostmanImporter) validatePostmanSchema(schema string) {
	if schema != postmanSchemaVersion {
		pi.logger.Info("Postman Collection schema mismatch", zap.String("expected", postmanSchemaVersion), zap.String("actual", schema))
	}
}

func (pi *PostmanImporter) extractGlobalVariables(variables []map[string]interface{}) map[string]string {
	globalVariables := make(map[string]string)

	for _, variable := range variables {
		// Skip disabled variables
		if disabled, ok := variable["disabled"].(bool); ok && disabled {
			continue
		}

		// Extract and validate variable key
		key, ok := variable["key"].(string)
		if !ok {
			pi.logger.Error("Global variable key is not a string", zap.Any("key", variable["key"]))
			continue
		}

		// Extract and validate variable value
		value, ok := variable["value"].(string)
		if !ok {
			// Its type, never the value: a collection's variables hold its
			// tokens and keys.
			pi.logger.Error("Global variable value is not a string", zap.String("type", fmt.Sprintf("%T", variable["value"])))
			continue
		}

		globalVariables[key] = value
	}

	// Resolve variable dependencies
	for key, value := range globalVariables {
		globalVariables[key] = replaceTemplateVars(value, globalVariables)
	}

	return globalVariables
}

func (pi *PostmanImporter) sendRequest(req models.HTTPReq, basePath string) (models.HTTPResp, error) {

	var err error
	if basePath != "" {
		req.URL, err = utils.ReplaceBaseURL(req.URL, basePath)
		if err != nil {
			pi.logger.Error("failed to replace hostname", zap.Error(utils.WithholdInput(err)))
			return models.HTTPResp{}, err
		}
	}

	httpReq, err := http.NewRequest(string(req.Method), req.URL, strings.NewReader(req.Body))
	if err != nil {
		pi.logger.Error("failed to create HTTP request", zap.Error(utils.WithholdInput(err)))
		return models.HTTPResp{}, err
	}

	for key, value := range req.Header {
		httpReq.Header.Set(key, value)
	}

	// add timeout to the request
	client := &http.Client{
		Timeout: 60 * time.Second,
	}

	if req.ProtoMajor != 0 || req.ProtoMinor != 0 {
		httpReq.ProtoMajor = req.ProtoMajor
		httpReq.ProtoMinor = req.ProtoMinor
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		pi.logger.Error("failed to send HTTP request", zap.Error(utils.WithholdInput(err)))
		return models.HTTPResp{}, err
	}

	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			pi.logger.Error("failed to close response body", zap.Error(cerr))
		}
	}()

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		pi.logger.Error("failed to read response body", zap.Error(err))
		return models.HTTPResp{}, err
	}

	response := models.HTTPResp{
		StatusCode:    resp.StatusCode,
		StatusMessage: resp.Status,
		Header:        make(map[string]string),
		Body:          string(responseBody),
	}

	for key, value := range resp.Header {
		response.Header[key] = strings.Join(value, ",")
	}
	// Use the response.Body field to avoid unused write error
	pi.logger.Info("Response Body", zap.Int("bytes", len(response.Body)))

	return response, nil
}

func (pi *PostmanImporter) importTestSets(collection *PostmanCollectionStruct, globalVariables map[string]string, basePath string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current working directory: %w", err)
	}

	if err := validateCollectionTestSetNames(collection); err != nil {
		return err
	}

	testCounter := 0
	var itemsToProcess []TestData

	// Postman lets two folders share a name, and both write to the test set of
	// that name, so numbering is kept per test set: the second folder's tests
	// follow the first's instead of overwriting test-1, test-2, and so on.
	folderCounters := make(map[string]int)

	if len(collection.Items.PostmanItems) > 0 {
		for _, item := range collection.Items.PostmanItems {
			requests := item.CollectRequests()
			if len(requests) == 0 {
				continue
			}

			testSet := item.Name
			if item.Name == "" {
				testSet = pi.generateTestSetName()
			} else if err := validateTestSetName(testSet); err != nil {
				return err
			}

			testSetPath := filepath.Join(cwd, "keploy", testSet)
			testsPath := filepath.Join(testSetPath, "tests")

			folderCounter := folderCounters[testSet]
			for i := range requests {
				if err := pi.processEmptyResponse(&requests[i], globalVariables, basePath); err != nil {
					return err
				}

				if err := pi.writeTestData(requests[i], filepath.Join(cwd, "keploy"), testsPath, globalVariables, &folderCounter); err != nil {
					return fmt.Errorf("failed to write test data: %w", err)
				}
			}
			folderCounters[testSet] = folderCounter
		}
	}

	if len(collection.Items.TestDataItems) > 0 {
		testSetName := pi.generateTestSetName()
		testSetPath := filepath.Join(cwd, "keploy", testSetName)
		testsPath := filepath.Join(testSetPath, "tests")
		itemsToProcess = collection.Items.TestDataItems

		for _, testItem := range itemsToProcess {
			if err := pi.processEmptyResponse(&testItem, globalVariables, basePath); err != nil {
				return err
			}

			if err := pi.writeTestData(testItem, filepath.Join(cwd, "keploy"), testsPath, globalVariables, &testCounter); err != nil {
				return fmt.Errorf("failed to write test data: %w", err)
			}
		}

		return nil
	}

	return nil
}

func validateCollectionTestSetNames(collection *PostmanCollectionStruct) error {
	for _, item := range collection.Items.PostmanItems {
		if len(item.CollectRequests()) == 0 || item.Name == "" {
			continue
		}
		if err := validateTestSetName(item.Name); err != nil {
			return err
		}
	}
	return nil
}

func validateTestSetName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("invalid test set name %q: must be a simple directory name", name)
	}
	if filepath.IsAbs(name) || filepath.VolumeName(name) != "" || !filepath.IsLocal(name) ||
		hasWindowsDrivePrefix(name) || strings.ContainsAny(name, `/\`) ||
		strings.TrimRight(name, " .") == "" || hasControlChar(name) {
		return fmt.Errorf("invalid test set name %q: must be a simple directory name", name)
	}
	return nil
}

func hasWindowsDrivePrefix(name string) bool {
	return len(name) >= 2 &&
		((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) &&
		name[1] == ':'
}

func hasControlChar(name string) bool {
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func (pi *PostmanImporter) generateTestSetName() string {
	maxTestSetNumber := 0
	files, err := os.ReadDir(filepath.Join("keploy"))
	if err == nil {
		for _, file := range files {
			if file.IsDir() && strings.HasPrefix(file.Name(), testSetNamePrefix) {
				var testSetNumber int
				if _, err := fmt.Sscanf(file.Name(), testSetNamePrefix+"%d", &testSetNumber); err == nil && testSetNumber > maxTestSetNumber {
					maxTestSetNumber = testSetNumber
				}
			}
		}
	}
	return fmt.Sprintf("%s%d", testSetNamePrefix, maxTestSetNumber+1)
}

func (pi *PostmanImporter) scanForEmptyResponses(collection *PostmanCollectionStruct) bool {
	for _, item := range collection.Items.PostmanItems {
		requests := item.CollectRequests()
		for _, testItem := range requests {
			if len(testItem.Response) == 0 {
				pi.logger.Debug("Empty response found", zap.String("testItem", testItem.Name))
				return true
			}
		}
	}
	for _, testItem := range collection.Items.TestDataItems {
		if len(testItem.Response) == 0 {
			pi.logger.Debug("Empty response found", zap.String("testItem", testItem.Name))
			return true
		}
	}
	return false
}

// promptCancelGrace is how long a failed read of the answer waits for the context
// to be canceled, since an interrupt can end the read first.
const promptCancelGrace = 200 * time.Millisecond

// promptUserForCapture asks whether to capture the missing responses. It returns
// the context's error if the import is canceled while it waits for the answer.
func (pi *PostmanImporter) promptUserForCapture() (bool, error) {
	reader := bufio.NewReader(os.Stdin)
	fmt.Print("Some responses are empty. We need to hit the server to record these responses. Is your server running? (yes/no): ")

	type answer struct {
		text string
		err  error
	}
	// A blocked read of stdin cannot be interrupted, so it runs in a goroutine
	// that nothing waits for (an errgroup would): on cancellation it is left
	// behind and ends with the process. The buffer lets it finish if it can.
	answers := make(chan answer, 1)
	go func() {
		defer utils.Recover(pi.logger)
		text, err := reader.ReadString('\n')
		answers <- answer{text: text, err: err}
	}()

	select {
	case <-pi.ctx.Done():
		return false, pi.ctx.Err()
	case a := <-answers:
		// The interrupt that canceled the import can also end the read.
		if err := pi.ctx.Err(); err != nil {
			return false, err
		}
		if a.err != nil {
			// On Windows, Ctrl+C can end the read with io.EOF slightly before the
			// context is canceled, so give the cancellation a moment to arrive
			// before treating this as a plain input failure.
			select {
			case <-pi.ctx.Done():
				return false, pi.ctx.Err()
			case <-time.After(promptCancelGrace):
			}
			pi.logger.Error("Failed to read user input", zap.Error(a.err))
			return false, nil
		}
		return strings.TrimSpace(strings.ToLower(a.text)) == "yes", nil
	}
}

func (pi *PostmanImporter) processEmptyResponse(testItem *TestData, globalVariables map[string]string, basePath string) error {
	if len(testItem.Response) != 0 {
		return nil
	}

	if !pi.toCapture {
		pi.logger.Info("Skipping request capture as basePath is not provided")
		return nil
	}

	req := constructRequest(&testItem.Request, globalVariables)
	if req.URL != "" {
		resp, err := pi.sendRequest(req, basePath)
		if err != nil {
			return fmt.Errorf("failed to send request: %w", err)
		}

		var result []map[string]string
		for key, value := range resp.Header {
			result = append(result, map[string]string{
				"key":   key,
				"value": value,
			})
		}

		response := PostmanResponse{
			Name:            "New Request",
			Body:            resp.Body,
			Status:          resp.StatusMessage,
			Code:            resp.StatusCode,
			OriginalRequest: &testItem.Request,
			Header:          result,
		}
		testItem.Response = append(testItem.Response, response)
		return nil
	}
	pi.logger.Error("URL is empty", zap.String("testItem", testItem.Name))
	return fmt.Errorf("URL is empty")
}

func (pi *PostmanImporter) writeTestData(testItem TestData, root, testsPath string, globalVariables map[string]string, testCounter *int) error {
	for _, response := range testItem.Response {
		testName := fmt.Sprintf("test-%d", *testCounter+1)

		requestSchema := constructRequest(response.OriginalRequest, globalVariables)
		if response.OriginalRequest == nil {
			requestSchema = constructRequest(&testItem.Request, globalVariables)
		}

		responseSchema := constructResponse(response)

		testCase := &yaml.NetworkTrafficDoc{
			Version: models.GetVersion(),
			Kind:    models.HTTP,
			Name:    testItem.Name,
		}

		if err := testCase.Spec.Encode(&models.HTTPSchema{
			Request:  requestSchema,
			Response: responseSchema,
		}); err != nil {
			return fmt.Errorf("failed to encode test case: %w", err)
		}

		testCase.Curl = pkg.MakeCurlCommand(requestSchema)

		testResultBytes, err := yaml.MarshalDocIndent(pi.Format, testCase)
		if err != nil {
			return fmt.Errorf("failed to marshal test result: %w", err)
		}

		if err := yaml.WriteRecordingFileF(pi.ctx, pi.logger, root, testsPath, testName, testResultBytes, false, pi.Format); err != nil {
			return fmt.Errorf("failed to write test result: %w", err)
		}

		(*testCounter)++
	}
	return nil
}

func constructRequest(req *PostmanRequest, variables map[string]string) models.HTTPReq {
	if req == nil {
		return models.HTTPReq{}
	}

	headers := extractHeaders(req.Header)
	for key, value := range headers {
		headers[key] = replaceTemplateVars(value, variables)
	}
	url := extractURL(req.URL)

	requestSchema := models.HTTPReq{
		URL:    replaceTemplateVars(url, variables),
		Method: models.Method(req.Method),
		Header: headers,
	}

	// Process request body based on mode
	switch req.Body.Mode {
	case "raw":
		requestSchema.Body = replaceTemplateVars(req.Body.Raw, variables)
	case "urlencoded":
		requestSchema.Body = processUrlencodedBody(resolveItemValues(req.Body.Urlencoded, variables))
	case "formdata":
		requestSchema.Form = processFormdataBody(resolveItemValues(req.Body.Formdata, variables))
	}

	return requestSchema
}

// resolveItemValues returns a copy of Postman key/value items with variables
// replaced in their text values. It runs before a body is encoded, because url
// encoding would turn a placeholder into %7B%7Bname%7D%7D. File sources are
// left alone.
func resolveItemValues(items []map[string]interface{}, variables map[string]string) []map[string]interface{} {
	if len(variables) == 0 {
		return items
	}
	resolved := make([]map[string]interface{}, len(items))
	for i, item := range items {
		copied := make(map[string]interface{}, len(item))
		for k, v := range item {
			copied[k] = v
		}
		if value, ok := item["value"].(string); ok {
			copied["value"] = replaceTemplateVars(value, variables)
		}
		if values := stringValues(item["values"]); len(values) > 0 {
			out := make([]string, len(values))
			for j, value := range values {
				out[j] = replaceTemplateVars(value, variables)
			}
			copied["values"] = out
		}
		resolved[i] = copied
	}
	return resolved
}

func extractHeaders(headers []map[string]interface{}) map[string]string {
	headersMap := make(map[string]string)
	for _, header := range headers {
		key, okKey := header["key"].(string)
		value, okVal := header["value"].(string)
		if okKey && okVal {
			headersMap[key] = value
		}
	}
	return headersMap
}

func extractURL(url interface{}) string {
	switch v := url.(type) {
	case string:
		return v
	case map[string]interface{}:
		if raw, ok := v["raw"].(string); ok && raw != "" {
			return raw
		}
		return buildURLFromParts(v)
	default:
		return ""
	}
}

// buildURLFromParts assembles a Postman url object that has no raw string,
// following Postman's own serialisation of its parts.
func buildURLFromParts(u map[string]interface{}) string {
	var b strings.Builder

	if protocol, _ := u["protocol"].(string); protocol != "" {
		b.WriteString(protocol)
		if !strings.HasSuffix(protocol, "://") {
			b.WriteString("://")
		}
	}
	if host := strings.Join(stringValues(u["host"]), "."); host != "" {
		b.WriteString(host)
	}
	if port, _ := u["port"].(string); port != "" {
		b.WriteString(":")
		b.WriteString(port)
	}
	b.WriteString(buildURLPath(u["path"]))
	b.WriteString(buildURLQuery(u["query"]))
	if hash, _ := u["hash"].(string); hash != "" {
		b.WriteString("#")
		b.WriteString(hash)
	}

	return b.String()
}

func buildURLPath(path interface{}) string {
	switch p := path.(type) {
	case string:
		if p == "" {
			return ""
		}
		if strings.HasPrefix(p, "/") {
			return p
		}
		return "/" + p
	case []string:
		return joinURLPathSegments(p)
	case []interface{}:
		segments := make([]string, 0, len(p))
		for _, segment := range p {
			switch s := segment.(type) {
			case string:
				segments = append(segments, s)
			case map[string]interface{}:
				if value, ok := s["value"].(string); ok {
					segments = append(segments, value)
				}
			}
		}
		return joinURLPathSegments(segments)
	default:
		return ""
	}
}

func joinURLPathSegments(segments []string) string {
	if len(segments) == 0 {
		return ""
	}
	return "/" + strings.Join(segments, "/")
}

func buildURLQuery(query interface{}) string {
	var params []string
	addParam := func(param map[string]interface{}) {
		if disabled, ok := param["disabled"].(bool); ok && disabled {
			return
		}
		key, hasKey := param["key"].(string)
		value, hasValue := param["value"].(string)
		if !hasKey && !hasValue {
			return
		}
		paramStr := ""
		if hasKey {
			paramStr = normalizeQueryParam(key, true)
		}
		if hasValue {
			paramStr += "=" + normalizeQueryParam(value, false)
		}
		if paramStr != "" {
			params = append(params, paramStr)
		}
	}
	switch q := query.(type) {
	case []interface{}:
		for _, item := range q {
			if param, ok := item.(map[string]interface{}); ok {
				addParam(param)
			}
		}
	case []map[string]interface{}:
		for _, param := range q {
			addParam(param)
		}
	}
	if len(params) == 0 {
		return ""
	}
	return "?" + strings.Join(params, "&")
}

// normalizeQueryParam encodes characters that would change the query string
// when parsed back, matching Postman's query parameter serialisation.
func normalizeQueryParam(value string, encodeEquals bool) string {
	value = strings.ReplaceAll(value, "&", "%26")
	value = strings.ReplaceAll(value, "#", "%23")
	if encodeEquals {
		value = strings.ReplaceAll(value, "=", "%3D")
	}
	return value
}

func processUrlencodedBody(body []map[string]interface{}) string {
	var keyValues []string
	for _, item := range body {
		key, okKey := item["key"].(string)
		value, okVal := item["value"].(string)
		if okKey && okVal {
			keyValues = append(keyValues, url.QueryEscape(key)+"="+url.QueryEscape(value))
		}
	}
	return strings.Join(keyValues, "&")
}

func processFormdataBody(body []map[string]interface{}) []models.FormData {
	form := []models.FormData{}
	for _, formData := range body {
		if disabled, ok := formData["disabled"].(bool); ok && disabled {
			continue
		}
		key, okKey := formData["key"].(string)
		if !okKey || key == "" {
			continue
		}
		if fieldType, _ := formData["type"].(string); fieldType == "file" {
			var paths []string
			for _, p := range stringValues(formData["src"]) {
				if p != "" {
					paths = append(paths, p)
				}
			}
			// Note: Postman exports typically record host absolute paths in src;
			// replay's OpenRecordingFile enforces recording-directory containment,
			// so absolute paths must be made relative to the recording if replayed.
			form = append(form, models.FormData{
				Key:   key,
				Paths: paths,
			})
			continue
		}
		var values []string
		if vals := stringValues(formData["values"]); len(vals) > 0 {
			values = vals
		} else if val, ok := formData["value"].(string); ok {
			values = []string{val}
		}
		if len(values) > 0 {
			form = append(form, models.FormData{
				Key:    key,
				Values: values,
			})
		}
	}
	return form
}

func stringValues(v interface{}) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []string:
		if len(v) == 0 {
			return nil
		}
		return append([]string(nil), v...)
	case []interface{}:
		values := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				values = append(values, s)
			}
		}
		return values
	default:
		return nil
	}
}

func constructResponse(res PostmanResponse) models.HTTPResp {
	headers := make(map[string]string)
	for _, header := range res.Header {
		headers[header["key"]] = header["value"]
	}

	return models.HTTPResp{
		Body:          res.Body,
		StatusMessage: res.Status,
		StatusCode:    res.Code,
		Header:        headers,
	}
}

func replaceTemplateVars(input string, variables map[string]string) string {
	re := regexp.MustCompile(`\{\{\s*([\w.-]+)\s*\}\}`)

	return re.ReplaceAllStringFunc(input, func(match string) string {
		submatches := re.FindStringSubmatch(match)
		if len(submatches) > 1 {
			if replacement, exists := variables[submatches[1]]; exists {
				return replacement
			}
		}
		return match
	})
}

type PostmanCollectionStruct struct {
	Info struct {
		PostmanID string `json:"_postman_id"`
		Name      string `json:"name"`
		Schema    string `json:"schema"`
	} `json:"info"`
	Items     ItemsContainer           `json:"item"`
	Variables []map[string]interface{} `json:"variable"`
}

type PostmanCollection struct {
	Info struct {
		PostmanID string `json:"_postman_id"`
		Name      string `json:"name"`
		Schema    string `json:"schema"`
	} `json:"info"`
	Items     json.RawMessage          `json:"item"`
	Variables []map[string]interface{} `json:"variable"`
}

type ItemsContainer struct {
	PostmanItems  []PostmanItem
	TestDataItems []TestData
}

type PostmanItem struct {
	Name      string                   `json:"name"`
	Variables []map[string]interface{} `json:"variable,omitempty"`
	Item      []PostmanItemNode        `json:"item"`
}

// CollectRequests returns all leaf requests contained in the folder and its
// nested subfolders in depth-first traversal order.
func (pi *PostmanItem) CollectRequests() []TestData {
	if pi == nil {
		return nil
	}
	var reqs []TestData
	for i := range pi.Item {
		pi.Item[i].collectRequests(&reqs)
	}
	return reqs
}

// PostmanItemNode represents a Postman collection item entry, which may be a
// leaf request, a nested subfolder of items, or both.
type PostmanItemNode struct {
	Name      string                   `json:"name"`
	Request   *PostmanRequest          `json:"request,omitempty"`
	Response  []PostmanResponse        `json:"response,omitempty"`
	Item      []PostmanItemNode        `json:"item,omitempty"`
	Variables []map[string]interface{} `json:"variable,omitempty"`
}

// CollectRequests returns all requests at or beneath this node in depth-first
// traversal order.
func (n *PostmanItemNode) CollectRequests() []TestData {
	if n == nil {
		return nil
	}
	var reqs []TestData
	n.collectRequests(&reqs)
	return reqs
}

func (n *PostmanItemNode) collectRequests(out *[]TestData) {
	if n == nil {
		return
	}
	if n.Request != nil {
		*out = append(*out, TestData{
			Name:      n.Name,
			Request:   *n.Request,
			Response:  n.Response,
			Variables: n.Variables,
		})
	}
	for i := range n.Item {
		n.Item[i].collectRequests(out)
	}
}

type TestData struct {
	Name      string                   `json:"name"`
	Request   PostmanRequest           `json:"request"`
	Response  []PostmanResponse        `json:"response"`
	Variables []map[string]interface{} `json:"variable"`
}

type PostmanRequest struct {
	Method string                   `json:"method"`
	Header []map[string]interface{} `json:"header"`
	Body   PostmanRequestBody       `json:"body"`
	URL    interface{}              `json:"url"`
}

type PostmanRequestBody struct {
	Mode       string                   `json:"mode"`
	Raw        string                   `json:"raw"`
	Urlencoded []map[string]interface{} `json:"urlencoded"`
	Formdata   []map[string]interface{} `json:"formdata"`
	Options    map[string]interface{}   `json:"options"`
}

type PostmanResponse struct {
	Name            string              `json:"name"`
	Body            string              `json:"body"`
	Status          string              `json:"status"`
	Code            int                 `json:"code"`
	OriginalRequest *PostmanRequest     `json:"originalRequest,omitempty"`
	Header          []map[string]string `json:"header"`
}

func (ic *ItemsContainer) UnmarshalJSON(data []byte) error {
	var rawItems []json.RawMessage
	if err := json.Unmarshal(data, &rawItems); err != nil {
		return err
	}

	for _, raw := range rawItems {
		var shape struct {
			Item    *json.RawMessage `json:"item"`
			Request *json.RawMessage `json:"request"`
		}
		if err := json.Unmarshal(raw, &shape); err != nil {
			return err
		}

		if shape.Item != nil {
			var folder PostmanItem
			if err := json.Unmarshal(raw, &folder); err != nil {
				return err
			}
			ic.PostmanItems = append(ic.PostmanItems, folder)
			continue
		}

		if shape.Request != nil {
			var item TestData
			if err := json.Unmarshal(raw, &item); err != nil {
				return err
			}
			ic.TestDataItems = append(ic.TestDataItems, item)
		}
	}

	return nil
}

func (ic ItemsContainer) MarshalJSON() ([]byte, error) {
	if len(ic.PostmanItems) > 0 && len(ic.TestDataItems) > 0 {
		all := make([]interface{}, 0, len(ic.PostmanItems)+len(ic.TestDataItems))
		for _, pi := range ic.PostmanItems {
			all = append(all, pi)
		}
		for _, td := range ic.TestDataItems {
			all = append(all, td)
		}
		return json.Marshal(all)
	}
	if len(ic.PostmanItems) > 0 {
		return json.Marshal(ic.PostmanItems)
	}
	return json.Marshal(ic.TestDataItems)
}
