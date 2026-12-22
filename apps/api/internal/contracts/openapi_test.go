package contracts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRegistryOpenAPIContract(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate OpenAPI contract test source")
	}
	repositoryRoot := filepath.Join(filepath.Dir(sourceFile), "..", "..", "..", "..")
	specPath := filepath.Join(repositoryRoot, "packages", "contracts", "openapi", "registry.yaml")
	specData, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read Registry OpenAPI contract: %v", err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(specData, &document); err != nil {
		t.Fatalf("parse Registry OpenAPI contract: %v", err)
	}
	if got, _ := document["openapi"].(string); got != "3.1.0" {
		t.Fatalf("OpenAPI version = %q, want 3.1.0", got)
	}
	paths, ok := document["paths"].(map[string]any)
	if !ok {
		t.Fatal("Registry OpenAPI contract has no paths object")
	}
	if got, want := len(paths), 18; got != want {
		t.Fatalf("documented Registry paths = %d, want %d", got, want)
	}
	for path, value := range paths {
		pathItem, ok := value.(map[string]any)
		if !ok {
			t.Errorf("path %q is not an object", path)
			continue
		}
		for method, operation := range pathItem {
			if method == "parameters" {
				continue
			}
			operationObject, ok := operation.(map[string]any)
			if !ok {
				t.Errorf("operation %s %s is not an object", method, path)
				continue
			}
			if operationID, ok := operationObject["operationId"].(string); !ok || operationID == "" {
				t.Errorf("operation %s %s has no operationId", method, path)
			}
		}
	}
	if err := validateExternalSchemaRefs(document, filepath.Dir(specPath)); err != nil {
		t.Fatal(err)
	}
}

func TestPlatformAPIOpenAPIContract(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate OpenAPI contract test source")
	}
	repositoryRoot := filepath.Join(filepath.Dir(sourceFile), "..", "..", "..", "..")
	specPath := filepath.Join(repositoryRoot, "packages", "contracts", "openapi", "platform-api.yaml")
	specData, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read Platform API OpenAPI contract: %v", err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(specData, &document); err != nil {
		t.Fatalf("parse Platform API OpenAPI contract: %v", err)
	}
	if got, _ := document["openapi"].(string); got != "3.1.0" {
		t.Fatalf("OpenAPI version = %q, want 3.1.0", got)
	}
	paths, ok := document["paths"].(map[string]any)
	if !ok {
		t.Fatal("Platform API OpenAPI contract has no paths object")
	}

	// Verify all expected paths are present.
	expectedPaths := []string{
		"/api/v1/auth/login",
		"/healthz",
		"/readyz",
		"/metrics",
		"/api/v1/registry/roles",
		"/api/v1/registry/roles/{id}",
		"/api/v1/registry/teams",
		"/api/v1/registry/processes",
	}
	for _, p := range expectedPaths {
		if _, ok := paths[p]; !ok {
			t.Errorf("expected path %q not found in Platform API spec", p)
		}
	}

	// Verify security scheme.
	components, _ := document["components"].(map[string]any)
	securitySchemes, _ := components["securitySchemes"].(map[string]any)
	bearer, ok := securitySchemes["bearerAuth"].(map[string]any)
	if !ok {
		t.Fatal("bearerAuth security scheme not found")
	}
	if got, _ := bearer["scheme"].(string); got != "bearer" {
		t.Errorf("bearerAuth scheme = %q, want bearer", got)
	}
	if got, _ := bearer["bearerFormat"].(string); got != "JWT" {
		t.Errorf("bearerAuth bearerFormat = %q, want JWT", got)
	}

	// Verify login endpoint.
	loginPath, ok := paths["/api/v1/auth/login"].(map[string]any)
	if !ok {
		t.Fatal("/api/v1/auth/login path not found")
	}
	if _, ok := loginPath["post"]; !ok {
		t.Error("POST /api/v1/auth/login not found")
	}

	for path, value := range paths {
		pathItem, ok := value.(map[string]any)
		if !ok {
			t.Errorf("path %q is not an object", path)
			continue
		}
		for method, operation := range pathItem {
			if method == "parameters" {
				continue
			}
			operationObject, ok := operation.(map[string]any)
			if !ok {
				t.Errorf("operation %s %s is not an object", method, path)
				continue
			}
			if operationID, ok := operationObject["operationId"].(string); !ok || operationID == "" {
				t.Errorf("operation %s %s has no operationId", method, path)
			}
		}
	}
	if err := validateExternalSchemaRefs(document, filepath.Dir(specPath)); err != nil {
		t.Fatal(err)
	}
}

// TestPlatformAPIRunDetailSpecsSnapshotSchema pins the RunDetail.specs_snapshot
// contract to the resolvable snapshot set (ADR-027 point 6, issue #185): exactly
// team_version, process_version and role_versions, closed to extra properties,
// and nullable because legacy rows may still hold NULL.
func TestPlatformAPIRunDetailSpecsSnapshotSchema(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate OpenAPI contract test source")
	}
	repositoryRoot := filepath.Join(filepath.Dir(sourceFile), "..", "..", "..", "..")
	specPath := filepath.Join(repositoryRoot, "packages", "contracts", "openapi", "platform-api.yaml")
	specData, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read Platform API OpenAPI contract: %v", err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(specData, &document); err != nil {
		t.Fatalf("parse Platform API OpenAPI contract: %v", err)
	}
	components, _ := document["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	runDetail, ok := schemas["RunDetail"].(map[string]any)
	if !ok {
		t.Fatal("RunDetail schema not found")
	}
	allOf, ok := runDetail["allOf"].([]any)
	if !ok || len(allOf) < 2 {
		t.Fatal("RunDetail schema must declare an allOf with the detail projection")
	}
	detailPart, ok := allOf[1].(map[string]any)
	if !ok {
		t.Fatal("RunDetail allOf[1] is not an object")
	}
	properties, _ := detailPart["properties"].(map[string]any)
	snapshot, ok := properties["specs_snapshot"].(map[string]any)
	if !ok {
		t.Fatal("RunDetail.specs_snapshot schema not found")
	}
	if got, _ := snapshot["type"].(string); got != "object" {
		t.Errorf("specs_snapshot type = %q, want object", got)
	}
	if nullable, _ := snapshot["nullable"].(bool); !nullable {
		t.Error("specs_snapshot must stay nullable for legacy NULL rows")
	}
	if additional, ok := snapshot["additionalProperties"].(bool); !ok || additional {
		t.Errorf("specs_snapshot additionalProperties = %v, want false", snapshot["additionalProperties"])
	}
	requiredRaw, ok := snapshot["required"].([]any)
	if !ok {
		t.Fatal("specs_snapshot has no required list")
	}
	required := make([]string, 0, len(requiredRaw))
	for _, entry := range requiredRaw {
		value, ok := entry.(string)
		if !ok {
			t.Fatalf("specs_snapshot.required entry %v is not a string", entry)
		}
		required = append(required, value)
	}
	if wantRequired := []string{"team_version", "process_version", "role_versions"}; !reflect.DeepEqual(required, wantRequired) {
		t.Errorf("specs_snapshot.required = %v, want %v", required, wantRequired)
	}
	snapshotProperties, ok := snapshot["properties"].(map[string]any)
	if !ok {
		t.Fatal("specs_snapshot has no properties object")
	}
	want := []string{"process_version", "role_versions", "team_version"}
	got := make([]string, 0, len(snapshotProperties))
	for key := range snapshotProperties {
		got = append(got, key)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("specs_snapshot properties = %v, want exactly %v", got, want)
	}
	for _, key := range []string{"team_version", "process_version"} {
		property, _ := snapshotProperties[key].(map[string]any)
		if propertyType, _ := property["type"].(string); propertyType != "string" {
			t.Errorf("specs_snapshot.%s type = %q, want string", key, propertyType)
		}
	}
	roleVersions, ok := snapshotProperties["role_versions"].(map[string]any)
	if !ok {
		t.Fatal("specs_snapshot.role_versions schema is not an object")
	}
	if roleVersionsType, _ := roleVersions["type"].(string); roleVersionsType != "array" {
		t.Errorf("specs_snapshot.role_versions type = %q, want array", roleVersionsType)
	}
	roleVersionItems, ok := roleVersions["items"].(map[string]any)
	if !ok {
		t.Fatal("specs_snapshot.role_versions.items schema is not an object")
	}
	if itemType, _ := roleVersionItems["type"].(string); itemType != "object" {
		t.Errorf("specs_snapshot.role_versions.items.type = %q, want object", itemType)
	}
	if additional, ok := roleVersionItems["additionalProperties"].(bool); !ok || additional {
		t.Errorf("specs_snapshot.role_versions.items.additionalProperties = %v, want false", roleVersionItems["additionalProperties"])
	}
	itemRequiredRaw, ok := roleVersionItems["required"].([]any)
	if !ok {
		t.Fatal("specs_snapshot.role_versions.items has no required list")
	}
	itemRequired := make([]string, 0, len(itemRequiredRaw))
	for _, entry := range itemRequiredRaw {
		value, ok := entry.(string)
		if !ok {
			t.Fatalf("specs_snapshot.role_versions.items.required entry %v is not a string", entry)
		}
		itemRequired = append(itemRequired, value)
	}
	if wantRequired := []string{"name", "version"}; !reflect.DeepEqual(itemRequired, wantRequired) {
		t.Errorf("specs_snapshot.role_versions.items.required = %v, want %v", itemRequired, wantRequired)
	}
	itemProperties, ok := roleVersionItems["properties"].(map[string]any)
	if !ok {
		t.Fatal("specs_snapshot.role_versions.items has no properties object")
	}
	itemPropertyNames := make([]string, 0, len(itemProperties))
	for key := range itemProperties {
		itemPropertyNames = append(itemPropertyNames, key)
	}
	sort.Strings(itemPropertyNames)
	if wantProperties := []string{"name", "version"}; !reflect.DeepEqual(itemPropertyNames, wantProperties) {
		t.Errorf("specs_snapshot.role_versions.items.properties = %v, want exactly %v", itemPropertyNames, wantProperties)
	}
	for _, key := range []string{"name", "version"} {
		property, _ := itemProperties[key].(map[string]any)
		if propertyType, _ := property["type"].(string); propertyType != "string" {
			t.Errorf("specs_snapshot.role_versions.items.properties.%s type = %q, want string", key, propertyType)
		}
	}
}

// TestPlatformAPIStageRunStatusEnum pins the StageRun.status enum to the
// stage_runs.status CHECK values from migrations 0002 and 0020 (issue #212).
func TestPlatformAPIStageRunStatusEnum(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate OpenAPI contract test source")
	}
	repositoryRoot := filepath.Join(filepath.Dir(sourceFile), "..", "..", "..", "..")
	specPath := filepath.Join(repositoryRoot, "packages", "contracts", "openapi", "platform-api.yaml")
	specData, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read Platform API OpenAPI contract: %v", err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(specData, &document); err != nil {
		t.Fatalf("parse Platform API OpenAPI contract: %v", err)
	}
	components, _ := document["components"].(map[string]any)
	schemas, _ := components["schemas"].(map[string]any)
	stageRun, ok := schemas["StageRun"].(map[string]any)
	if !ok {
		t.Fatal("StageRun schema not found")
	}
	properties, _ := stageRun["properties"].(map[string]any)
	status, ok := properties["status"].(map[string]any)
	if !ok {
		t.Fatal("StageRun.status schema not found")
	}
	enumRaw, ok := status["enum"].([]any)
	if !ok {
		t.Fatal("StageRun.status has no enum")
	}
	got := make([]string, 0, len(enumRaw))
	for _, entry := range enumRaw {
		value, ok := entry.(string)
		if !ok {
			t.Fatalf("StageRun.status enum entry %v is not a string", entry)
		}
		got = append(got, value)
	}
	want := []string{"pending", "running", "approved", "rejected", "skipped", "cancelled", "failed"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("StageRun.status enum = %v, want %v", got, want)
	}
}

// TestPlatformAPIKillRunDescription pins the kill contract truth (#212 Part 6).
func TestPlatformAPIKillRunDescription(t *testing.T) {
	_, sourceFile, _, _ := runtime.Caller(0)
	specData, err := os.ReadFile(filepath.Join(filepath.Dir(sourceFile), "..", "..", "..", "..",
		"packages", "contracts", "openapi", "platform-api.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := yaml.Unmarshal(specData, &document); err != nil {
		t.Fatal(err)
	}
	paths, _ := document["paths"].(map[string]any)
	post, _ := paths["/api/v1/runs/{id}/kill"].(map[string]any)["post"].(map[string]any)
	description, _ := post["description"].(string)
	if !strings.Contains(description, "pending approvals") || !strings.Contains(description, "`stage_runs` and `task_runs` rows as `cancelled`") || strings.Contains(description, "#212") {
		t.Errorf("kill description does not match the contract truth: %q", description)
	}
}

func validateExternalSchemaRefs(value any, openAPIDirectory string) error {
	switch current := value.(type) {
	case map[string]any:
		if ref, ok := current["$ref"].(string); ok && filepath.Ext(ref) == ".json" {
			schemaPath := filepath.Clean(filepath.Join(openAPIDirectory, filepath.FromSlash(ref)))
			schemaData, err := os.ReadFile(schemaPath)
			if err != nil {
				return err
			}
			var schema map[string]any
			if err := json.Unmarshal(schemaData, &schema); err != nil {
				return err
			}
			if schema["$schema"] == nil {
				return fmt.Errorf("external JSON Schema has no $schema dialect: %s", schemaPath)
			}
		}
		for _, child := range current {
			if err := validateExternalSchemaRefs(child, openAPIDirectory); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range current {
			if err := validateExternalSchemaRefs(child, openAPIDirectory); err != nil {
				return err
			}
		}
	}
	return nil
}
