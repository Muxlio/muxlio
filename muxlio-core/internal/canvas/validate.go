package canvas

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed schema/v1.json
var schemaV1Bytes []byte

const (
	MaxDocumentSizeBytes = 1024 * 1024 // 1 MiB
	MaxInlineDataBytes   = 256 * 1024  // 256 KiB
	MaxComponentCount    = 500
	MaxTreeDepth         = 16
	MaxJSONNesting       = 128
)

var (
	compiledSchema *jsonschema.Schema
	schemaInitOnce sync.Once
	schemaInitErr  error

	dataRefTypesOnce sync.Once
	dataRefTypes     map[string]bool
)

// componentDataIsRef reports whether the schema allows a dataRef in the
// component's data property. Other components (json) carry arbitrary data.
func isSafeCanvasHref(href string) bool {
	lower := strings.ToLower(strings.TrimSpace(href))
	return strings.HasPrefix(lower, "https:") ||
		strings.HasPrefix(lower, "http:") ||
		strings.HasPrefix(lower, "mailto:")
}

func componentDataIsRef(nodeType string) bool {
	dataRefTypesOnce.Do(func() {
		dataRefTypes = map[string]bool{}
		var schema struct {
			Defs struct {
				Node struct {
					AnyOf []struct {
						Properties struct {
							Type struct {
								Const string `json:"const"`
							} `json:"type"`
							Data json.RawMessage `json:"data"`
						} `json:"properties"`
					} `json:"anyOf"`
				} `json:"node"`
			} `json:"$defs"`
		}
		if json.Unmarshal(schemaV1Bytes, &schema) != nil {
			return
		}
		for _, variant := range schema.Defs.Node.AnyOf {
			if bytes.Contains(variant.Properties.Data, []byte(`"#/$defs/dataRef"`)) {
				dataRefTypes[variant.Properties.Type.Const] = true
			}
		}
	})
	return dataRefTypes[nodeType]
}

func getSchema() (*jsonschema.Schema, error) {
	schemaInitOnce.Do(func() {
		var raw any
		dec := json.NewDecoder(bytes.NewReader(schemaV1Bytes))
		dec.UseNumber()
		if err := dec.Decode(&raw); err != nil {
			schemaInitErr = fmt.Errorf("failed to decode embedded canvas schema: %w", err)
			return
		}
		compiler := jsonschema.NewCompiler()
		const url = "https://muxlio.dev/schemas/canvas/v1.json"
		if err := compiler.AddResource(url, raw); err != nil {
			schemaInitErr = fmt.Errorf("failed to add canvas schema resource: %w", err)
			return
		}
		compiled, err := compiler.Compile(url)
		if err != nil {
			schemaInitErr = fmt.Errorf("failed to compile canvas schema: %w", err)
			return
		}
		compiledSchema = compiled
	})
	return compiledSchema, schemaInitErr
}

// ValidationError describes a specific validation failure with field path.
type ValidationError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (e ValidationError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("%s: %s", e.Path, e.Message)
	}
	return e.Message
}

// ValidationResult summarizes the validation of a Canvas document.
type ValidationResult struct {
	Valid      bool              `json:"valid"`
	Components int               `json:"components"`
	Depth      int               `json:"depth"`
	Errors     []ValidationError `json:"errors,omitempty"`
}

// Validate validates a raw Canvas JSON document against the Canvas v1 specification.
func Validate(data []byte) (*ValidationResult, error) {
	res := &ValidationResult{Valid: false}

	if len(data) > MaxDocumentSizeBytes {
		err := ValidationError{
			Path:    "/",
			Message: fmt.Sprintf("document size %d bytes exceeds maximum allowed limit of %d bytes (1 MiB)", len(data), MaxDocumentSizeBytes),
		}
		res.Errors = append(res.Errors, err)
		return res, err
	}

	if len(bytes.TrimSpace(data)) == 0 {
		err := ValidationError{Path: "/", Message: "document is empty"}
		res.Errors = append(res.Errors, err)
		return res, err
	}

	var parsed any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		verr := ValidationError{Path: "/", Message: "invalid JSON: " + err.Error()}
		res.Errors = append(res.Errors, verr)
		return res, verr
	}

	// Reject extra trailing tokens
	if err := dec.Decode(new(any)); err != io.EOF {
		verr := ValidationError{Path: "/", Message: "unexpected trailing data after JSON document"}
		res.Errors = append(res.Errors, verr)
		return res, verr
	}

	docObj, ok := parsed.(map[string]any)
	if !ok {
		verr := ValidationError{Path: "/", Message: "root document must be a JSON object"}
		res.Errors = append(res.Errors, verr)
		return res, verr
	}

	// Prototype pollution key check
	if err := checkNoProtoKeys(parsed, "", 0); err != nil {
		res.Errors = append(res.Errors, *err)
		return res, *err
	}

	// Validate sources bounds
	declaredSources := make(map[string]struct{})
	if sourcesRaw, ok := docObj["sources"].(map[string]any); ok {
		for sName, sVal := range sourcesRaw {
			declaredSources[sName] = struct{}{}
			if sObj, ok := sVal.(map[string]any); ok {
				if inlineVal, ok := sObj["value"]; ok {
					inlineBytes, _ := json.Marshal(inlineVal)
					if len(inlineBytes) > MaxInlineDataBytes {
						verr := ValidationError{
							Path:    fmt.Sprintf("/sources/%s/value", sName),
							Message: fmt.Sprintf("inline source data size %d bytes exceeds maximum limit of %d bytes (256 KiB)", len(inlineBytes), MaxInlineDataBytes),
						}
						res.Errors = append(res.Errors, verr)
						return res, verr
					}
				}
			}
		}
	}

	// Collect declared controls and component IDs
	idSet := make(map[string]string) // id -> path
	stateIDs := make(map[string]struct{})

	if controlsRaw, ok := docObj["controls"].(map[string]any); ok {
		for cName, cVal := range controlsRaw {
			if cObj, ok := cVal.(map[string]any); ok {
				id, _ := cObj["id"].(string)
				path := fmt.Sprintf("/controls/%s", cName)
				if id == "" {
					id = cName
				}
				if prev, exists := idSet[id]; exists {
					verr := ValidationError{
						Path:    path,
						Message: fmt.Sprintf("duplicate control/component id %q (already defined at %s)", id, prev),
					}
					res.Errors = append(res.Errors, verr)
					return res, verr
				}
				idSet[id] = path
				stateIDs[id] = struct{}{}
			}
		}
	}

	contentNode, ok := docObj["content"].(map[string]any)
	if !ok {
		verr := ValidationError{Path: "/content", Message: "content root must be a component node object"}
		res.Errors = append(res.Errors, verr)
		return res, verr
	}

	componentCount := 0
	maxDepthFound := 0
	chartIDs := map[string]string{}
	tabsIDs := map[string]map[string]struct{}{}
	pageStackPages := map[string]map[string]struct{}{}

	var walkNode func(node map[string]any, currentDepth int, currentPath string) *ValidationError
	walkNode = func(node map[string]any, currentDepth int, currentPath string) *ValidationError {
		componentCount++
		if componentCount > MaxComponentCount {
			return &ValidationError{
				Path:    currentPath,
				Message: fmt.Sprintf("component count exceeded maximum limit of %d", MaxComponentCount),
			}
		}
		if currentDepth > maxDepthFound {
			maxDepthFound = currentDepth
		}
		if currentDepth > MaxTreeDepth {
			return &ValidationError{
				Path:    currentPath,
				Message: fmt.Sprintf("component tree depth %d exceeds maximum allowed depth of %d", currentDepth, MaxTreeDepth),
			}
		}

		id, _ := node["id"].(string)
		if id == "" {
			return &ValidationError{
				Path:    currentPath + "/id",
				Message: "component id is required",
			}
		}
		if prev, exists := idSet[id]; exists {
			return &ValidationError{
				Path:    currentPath + "/id",
				Message: fmt.Sprintf("duplicate component id %q (already defined at %s)", id, prev),
			}
		}
		idSet[id] = currentPath

		nodeType, _ := node["type"].(string)
		if nodeType == "select" || nodeType == "toggle" || nodeType == "search" {
			stateIDs[id] = struct{}{}
		}
		if nodeType == "barChart" || nodeType == "lineChart" {
			chartIDs[id] = nodeType
		}
		if nodeType == "tabs" {
			if tabsIDs[id] == nil {
				tabsIDs[id] = map[string]struct{}{}
			}
			if tabItems, ok := node["tabs"].([]any); ok {
				for i, t := range tabItems {
					if tObj, ok := t.(map[string]any); ok {
						tID, _ := tObj["id"].(string)
						if tID == "" {
							return &ValidationError{
								Path:    fmt.Sprintf("%s/tabs/%d/id", currentPath, i),
								Message: "tab id is required",
							}
						}
						tabsIDs[id][tID] = struct{}{}
					}
				}
			}
		}
		if nodeType == "pageAction" {
			action, _ := node["action"].(string)
			if action == "selectPage" {
				if pageID, _ := node["pageId"].(string); pageID == "" {
					return &ValidationError{
						Path:    currentPath + "/pageId",
						Message: "pageId is required when pageAction action is selectPage",
					}
				}
			}
		}
		if dataProp, ok := node["data"]; ok && componentDataIsRef(nodeType) {
			if dataRef, ok := dataProp.(map[string]any); ok {
				if src, ok := dataRef["source"].(string); ok {
					if _, declared := declaredSources[src]; !declared {
						return &ValidationError{
							Path:    currentPath + "/data/source",
							Message: fmt.Sprintf("referenced source %q is not defined in top-level sources", src),
						}
					}
				}
				if ptr, ok := dataRef["pointer"].(string); ok && ptr != "" {
					if !strings.HasPrefix(ptr, "/") {
						return &ValidationError{
							Path:    currentPath + "/data/pointer",
							Message: fmt.Sprintf("JSON pointer %q must start with '/'", ptr),
						}
					}
					// Check for dangerous traversal
					segments := strings.Split(ptr, "/")
					for _, seg := range segments {
						if seg == "__proto__" || seg == "prototype" || seg == "constructor" {
							return &ValidationError{
								Path:    currentPath + "/data/pointer",
								Message: fmt.Sprintf("JSON pointer %q contains forbidden prototype property %q", ptr, seg),
							}
						}
					}
				}
			}
		}

		// Recurse children
		if children, ok := node["children"].([]any); ok {
			for i, ch := range children {
				if chObj, ok := ch.(map[string]any); ok {
					if err := walkNode(chObj, currentDepth+1, fmt.Sprintf("%s/children/%d", currentPath, i)); err != nil {
						return err
					}
				}
			}
		}

		// Recurse tabs
		if tabs, ok := node["tabs"].([]any); ok {
			for i, t := range tabs {
				if tObj, ok := t.(map[string]any); ok {
					tID, _ := tObj["id"].(string)
					tPath := fmt.Sprintf("%s/tabs/%d", currentPath, i)
					if tID != "" {
						if prev, exists := idSet[tID]; exists {
							return &ValidationError{
								Path:    tPath + "/id",
								Message: fmt.Sprintf("duplicate tab id %q (already defined at %s)", tID, prev),
							}
						}
						idSet[tID] = tPath
					}
					if tabChildren, ok := tObj["children"].([]any); ok {
						for j, ch := range tabChildren {
							if chObj, ok := ch.(map[string]any); ok {
								if err := walkNode(chObj, currentDepth+1, fmt.Sprintf("%s/children/%d", tPath, j)); err != nil {
									return err
								}
							}
						}
					}
				}
			}
		}

		if nodeType == "pageStack" {
			if pages, ok := node["pages"].([]any); ok {
				if pageStackPages[id] == nil {
					pageStackPages[id] = map[string]struct{}{}
				}
				for i, p := range pages {
					if pObj, ok := p.(map[string]any); ok {
						pID, _ := pObj["id"].(string)
						pPath := fmt.Sprintf("%s/pages/%d", currentPath, i)
						if pID == "" {
							return &ValidationError{
								Path:    pPath + "/id",
								Message: "page id is required",
							}
						}
						if prev, exists := idSet[pID]; exists {
							return &ValidationError{
								Path:    pPath + "/id",
								Message: fmt.Sprintf("duplicate page id %q (already defined at %s)", pID, prev),
							}
						}
						idSet[pID] = pPath
						pageStackPages[id][pID] = struct{}{}
						if pageChildren, ok := pObj["children"].([]any); ok {
							for j, ch := range pageChildren {
								if chObj, ok := ch.(map[string]any); ok {
									if err := walkNode(chObj, currentDepth+1, fmt.Sprintf("%s/children/%d", pPath, j)); err != nil {
										return err
									}
								}
							}
						}
					}
				}
			}
		}

		return nil
	}

	if err := walkNode(contentNode, 1, "/content"); err != nil {
		res.Errors = append(res.Errors, *err)
		return res, *err
	}

	// Validate against JSON schema
	schema, err := getSchema()
	if err != nil {
		return nil, err
	}
	if err := schema.Validate(parsed); err != nil {
		verr := ValidationError{Path: "/", Message: err.Error()}
		res.Errors = append(res.Errors, verr)
		return res, verr
	}

	// Second pass: cross-reference filters, effects, and navigation targets.
	validateEffect := func(effect map[string]any, pfx string) *ValidationError {
		if effect == nil {
			return &ValidationError{Path: pfx, Message: "effect is required"}
		}
		kind, _ := effect["type"].(string)
		switch kind {
		case "setState":
			sid, _ := effect["stateId"].(string)
			if sid == "" {
				return &ValidationError{Path: pfx + "/stateId", Message: "stateId is required"}
			}
			if _, ok := stateIDs[sid]; !ok {
				return &ValidationError{Path: pfx + "/stateId", Message: fmt.Sprintf("state variable %q does not exist as a control id", sid)}
			}
		case "selectTab":
			tabsID, _ := effect["tabs"].(string)
			tabID, _ := effect["tabId"].(string)
			if _, ok := tabsIDs[tabsID]; !ok {
				return &ValidationError{Path: pfx + "/tabs", Message: fmt.Sprintf("tabs component %q does not exist", tabsID)}
			}
			if _, ok := tabsIDs[tabsID][tabID]; !ok {
				return &ValidationError{Path: pfx + "/tabId", Message: fmt.Sprintf("tab id %q is not defined in tabs %q", tabID, tabsID)}
			}
		case "selectPage":
			stackID, _ := effect["pageStack"].(string)
			pageID, _ := effect["pageId"].(string)
			if _, ok := pageStackPages[stackID]; !ok {
				return &ValidationError{Path: pfx + "/pageStack", Message: fmt.Sprintf("pageStack %q does not exist", stackID)}
			}
			if _, ok := pageStackPages[stackID][pageID]; !ok {
				return &ValidationError{Path: pfx + "/pageId", Message: fmt.Sprintf("page id %q is not defined in pageStack %q", pageID, stackID)}
			}
		case "backPage":
			stackID, _ := effect["pageStack"].(string)
			if _, ok := pageStackPages[stackID]; !ok {
				return &ValidationError{Path: pfx + "/pageStack", Message: fmt.Sprintf("pageStack %q does not exist", stackID)}
			}
		case "clearChartSelection":
			chartID, _ := effect["chartId"].(string)
			if _, ok := chartIDs[chartID]; !ok {
				return &ValidationError{Path: pfx + "/chartId", Message: fmt.Sprintf("chart %q does not exist", chartID)}
			}
		case "scrollTo":
			targetID, _ := effect["targetId"].(string)
			if targetID == "" {
				return &ValidationError{Path: pfx + "/targetId", Message: "targetId is required"}
			}
			if _, ok := idSet[targetID]; !ok {
				return &ValidationError{Path: pfx + "/targetId", Message: fmt.Sprintf("component %q does not exist", targetID)}
			}
		case "focusTab":
			tabsID, _ := effect["tabs"].(string)
			tabID, _ := effect["tabId"].(string)
			if _, ok := tabsIDs[tabsID]; !ok {
				return &ValidationError{Path: pfx + "/tabs", Message: fmt.Sprintf("tabs component %q does not exist", tabsID)}
			}
			if _, ok := tabsIDs[tabsID][tabID]; !ok {
				return &ValidationError{Path: pfx + "/tabId", Message: fmt.Sprintf("tab id %q is not defined in tabs %q", tabID, tabsID)}
			}
			if scrollID, _ := effect["scrollToId"].(string); scrollID != "" {
				if _, ok := idSet[scrollID]; !ok {
					return &ValidationError{Path: pfx + "/scrollToId", Message: fmt.Sprintf("component %q does not exist", scrollID)}
				}
			}
		default:
			return &ValidationError{Path: pfx + "/type", Message: fmt.Sprintf("unknown effect type %q", kind)}
		}
		return nil
	}
	validateWhen := func(when map[string]any, pfx string) *ValidationError {
		if when == nil {
			return &ValidationError{Path: pfx, Message: "when predicate is required"}
		}
		selectorCount := 0
		if tab, tabOk := when["tabActive"].(map[string]any); tabOk {
			selectorCount++
			tabsID, _ := tab["tabs"].(string)
			tabID, _ := tab["tabId"].(string)
			if _, exists := tabsIDs[tabsID]; !exists {
				return &ValidationError{Path: pfx + "/tabActive/tabs", Message: fmt.Sprintf("tabs component %q does not exist", tabsID)}
			}
			if _, exists := tabsIDs[tabsID][tabID]; !exists {
				return &ValidationError{Path: pfx + "/tabActive/tabId", Message: fmt.Sprintf("tab id %q is not defined", tabID)}
			}
		}
		if chartID, _ := when["chartSelected"].(string); chartID != "" {
			selectorCount++
			if _, exists := chartIDs[chartID]; !exists {
				return &ValidationError{Path: pfx + "/chartSelected", Message: fmt.Sprintf("chart %q does not exist", chartID)}
			}
		}
		if sid, _ := when["stateId"].(string); sid != "" {
			selectorCount++
			if _, exists := stateIDs[sid]; !exists {
				return &ValidationError{Path: pfx + "/stateId", Message: fmt.Sprintf("state variable %q does not exist", sid)}
			}
			if _, hasEq := when["equals"]; hasEq {
				if _, hasNot := when["notEquals"]; hasNot {
					return &ValidationError{Path: pfx, Message: "when cannot set both equals and notEquals"}
				}
			}
		}
		if selectorCount == 0 {
			return &ValidationError{Path: pfx, Message: "when predicate must include stateId, chartSelected, or tabActive"}
		}
		if selectorCount > 1 {
			return &ValidationError{Path: pfx, Message: "when predicate must use only one of stateId, chartSelected, or tabActive"}
		}
		return nil
	}

	validateDataFilter := func(filterObj map[string]any, pfx string) *ValidationError {
		if filterObj == nil {
			return nil
		}
		field, _ := filterObj["field"].(string)
		if field == "" {
			return &ValidationError{Path: pfx + "/field", Message: "filter field is required"}
		}
		if eqState, ok := filterObj["equalsState"].(string); ok && eqState != "" {
			if _, exists := stateIDs[eqState]; !exists {
				return &ValidationError{
					Path:    pfx + "/equalsState",
					Message: fmt.Sprintf("state variable %q referenced in equalsState does not exist as a control id", eqState),
				}
			}
		}
		if eqChart, ok := filterObj["equalsSelectedChart"].(string); ok && eqChart != "" {
			if _, exists := chartIDs[eqChart]; !exists {
				return &ValidationError{
					Path:    pfx + "/equalsSelectedChart",
					Message: fmt.Sprintf("chart component %q referenced in equalsSelectedChart does not exist as a barChart or lineChart id", eqChart),
				}
			}
		}
		if eqTab, ok := filterObj["equalsActiveTab"].(string); ok && eqTab != "" {
			if _, exists := tabsIDs[eqTab]; !exists {
				return &ValidationError{
					Path:    pfx + "/equalsActiveTab",
					Message: fmt.Sprintf("tabs component %q referenced in equalsActiveTab does not exist", eqTab),
				}
			}
		}
		return nil
	}

	var checkFilters func(node map[string]any, path string) *ValidationError
	checkFilters = func(node map[string]any, path string) *ValidationError {
		nodeType, _ := node["type"].(string)
		if nodeType == "link" {
			href, _ := node["href"].(string)
			if !isSafeCanvasHref(href) {
				return &ValidationError{
					Path:    path + "/href",
					Message: "href must use http:, https:, or mailto: scheme",
				}
			}
		}
		if dataProp, ok := node["data"]; ok && componentDataIsRef(nodeType) {
			if dataRef, ok := dataProp.(map[string]any); ok {
				if filterObj, ok := dataRef["filter"].(map[string]any); ok {
					if err := validateDataFilter(filterObj, path+"/data/filter"); err != nil {
						return err
					}
				}
				if filtersRaw, ok := dataRef["filters"].([]any); ok {
					for i, f := range filtersRaw {
						if fObj, ok := f.(map[string]any); ok {
							if err := validateDataFilter(fObj, fmt.Sprintf("%s/data/filters/%d", path, i)); err != nil {
								return err
							}
						}
					}
				}
			}
		}
		if nodeType == "when" {
			if wObj, ok := node["when"].(map[string]any); ok {
				if err := validateWhen(wObj, path+"/when"); err != nil {
					return err
				}
			}
		}
		if nodeType == "whenAll" || nodeType == "whenAny" {
			if conds, ok := node["conditions"].([]any); ok {
				for i, c := range conds {
					if cObj, ok := c.(map[string]any); ok {
						if err := validateWhen(cObj, fmt.Sprintf("%s/conditions/%d", path, i)); err != nil {
							return err
						}
					}
				}
			}
		}
		if children, ok := node["children"].([]any); ok {
			for i, ch := range children {
				if chObj, ok := ch.(map[string]any); ok {
					if err := checkFilters(chObj, fmt.Sprintf("%s/children/%d", path, i)); err != nil {
						return err
					}
				}
			}
		}
		if tabs, ok := node["tabs"].([]any); ok {
			for i, t := range tabs {
				if tObj, ok := t.(map[string]any); ok {
					tPath := fmt.Sprintf("%s/tabs/%d", path, i)
					if tabChildren, ok := tObj["children"].([]any); ok {
						for j, ch := range tabChildren {
							if chObj, ok := ch.(map[string]any); ok {
								if err := checkFilters(chObj, fmt.Sprintf("%s/children/%d", tPath, j)); err != nil {
									return err
								}
							}
						}
					}
				}
			}
		}
		if pages, ok := node["pages"].([]any); ok {
			for i, p := range pages {
				if pObj, ok := p.(map[string]any); ok {
					pPath := fmt.Sprintf("%s/pages/%d", path, i)
					if pageChildren, ok := pObj["children"].([]any); ok {
						for j, ch := range pageChildren {
							if chObj, ok := ch.(map[string]any); ok {
								if err := checkFilters(chObj, fmt.Sprintf("%s/children/%d", pPath, j)); err != nil {
									return err
								}
							}
						}
					}
				}
			}
		}
		if nodeType == "pageAction" {
			stackID, _ := node["pageStack"].(string)
			if stackID == "" {
				return &ValidationError{
					Path:    path + "/pageStack",
					Message: "pageStack must reference a pageStack component id",
				}
			}
			if _, exists := pageStackPages[stackID]; !exists {
				return &ValidationError{
					Path:    path + "/pageStack",
					Message: fmt.Sprintf("pageStack %q does not match any pageStack component id", stackID),
				}
			}
			if action, _ := node["action"].(string); action == "selectPage" {
				pageID, _ := node["pageId"].(string)
				if _, ok := pageStackPages[stackID][pageID]; !ok {
					return &ValidationError{
						Path:    path + "/pageId",
						Message: fmt.Sprintf("page id %q is not defined in pageStack %q", pageID, stackID),
					}
				}
			}
		}
		if nodeType == "when" {
			if wObj, ok := node["when"].(map[string]any); ok {
				if err := validateWhen(wObj, path+"/when"); err != nil {
					return err
				}
			}
		}
		if nodeType == "action" {
			if eff, ok := node["effect"].(map[string]any); ok {
				if err := validateEffect(eff, path+"/effect"); err != nil {
					return err
				}
			}
		}
		if nodeType == "buttonGroup" {
			if actions, ok := node["actions"].([]any); ok {
				for i, a := range actions {
					if aObj, ok := a.(map[string]any); ok {
						if eff, ok := aObj["effect"].(map[string]any); ok {
							if err := validateEffect(eff, fmt.Sprintf("%s/actions/%d/effect", path, i)); err != nil {
								return err
							}
						}
					}
				}
			}
		}
		if nodeType == "tabAction" {
			stackID, _ := node["tabs"].(string)
			tabID, _ := node["tabId"].(string)
			if stackID == "" {
				return &ValidationError{Path: path + "/tabs", Message: "tabs must reference a tabs component id"}
			}
			if _, exists := tabsIDs[stackID]; !exists {
				return &ValidationError{
					Path:    path + "/tabs",
					Message: fmt.Sprintf("tabs component %q does not exist", stackID),
				}
			}
			if tabID == "" {
				return &ValidationError{Path: path + "/tabId", Message: "tabId is required"}
			}
			if _, ok := tabsIDs[stackID][tabID]; !ok {
				return &ValidationError{
					Path:    path + "/tabId",
					Message: fmt.Sprintf("tab id %q is not defined in tabs component %q", tabID, stackID),
				}
			}
		}
		if nodeType == "table" {
			if rowTabNav, ok := node["rowTabNavigate"].(map[string]any); ok {
				tabsID, _ := rowTabNav["tabs"].(string)
				if _, exists := tabsIDs[tabsID]; !exists {
					return &ValidationError{
						Path:    path + "/rowTabNavigate/tabs",
						Message: fmt.Sprintf("tabs component %q does not exist", tabsID),
					}
				}
			}
			if rowNav, ok := node["rowNavigate"].(map[string]any); ok {
				stackID, _ := rowNav["pageStack"].(string)
				if _, exists := pageStackPages[stackID]; !exists {
					return &ValidationError{
						Path:    path + "/rowNavigate/pageStack",
						Message: fmt.Sprintf("pageStack %q does not match any pageStack component id", stackID),
					}
				}
			}
			if cols, ok := node["columns"].([]any); ok {
				for i, col := range cols {
					if colObj, ok := col.(map[string]any); ok {
						kind, _ := colObj["kind"].(string)
						if kind == "tabNavigate" {
							nav, ok := colObj["tabNavigate"].(map[string]any)
							if !ok {
								return &ValidationError{
									Path:    fmt.Sprintf("%s/columns/%d/tabNavigate", path, i),
									Message: "tabNavigate column kind requires a tabNavigate object",
								}
							}
							tabsID, _ := nav["tabs"].(string)
							if _, exists := tabsIDs[tabsID]; !exists {
								return &ValidationError{
									Path:    fmt.Sprintf("%s/columns/%d/tabNavigate/tabs", path, i),
									Message: fmt.Sprintf("tabs component %q does not exist", tabsID),
								}
							}
							tabID, _ := nav["tabId"].(string)
							tabField, _ := nav["tabIdField"].(string)
							if tabID == "" && tabField == "" {
								return &ValidationError{
									Path:    fmt.Sprintf("%s/columns/%d/tabNavigate", path, i),
									Message: "tabNavigate column requires tabId or tabIdField",
								}
							}
							if tabID != "" {
								if _, ok := tabsIDs[tabsID][tabID]; !ok {
									return &ValidationError{
										Path:    fmt.Sprintf("%s/columns/%d/tabNavigate/tabId", path, i),
										Message: fmt.Sprintf("tab id %q is not defined in tabs component %q", tabID, tabsID),
									}
								}
							}
							continue
						}
						if kind != "navigate" {
							continue
						}
						nav, ok := colObj["navigate"].(map[string]any)
						if !ok {
							return &ValidationError{
								Path:    fmt.Sprintf("%s/columns/%d/navigate", path, i),
								Message: "navigate column kind requires a navigate object",
							}
						}
						stackID, _ := nav["pageStack"].(string)
						if _, exists := pageStackPages[stackID]; !exists {
							return &ValidationError{
								Path:    fmt.Sprintf("%s/columns/%d/navigate/pageStack", path, i),
								Message: fmt.Sprintf("pageStack %q does not match any pageStack component id", stackID),
							}
						}
						pageID, _ := nav["pageId"].(string)
						pageField, _ := nav["pageIdField"].(string)
						if pageID == "" && pageField == "" {
							return &ValidationError{
								Path:    fmt.Sprintf("%s/columns/%d/navigate", path, i),
								Message: "navigate column requires pageId or pageIdField",
							}
						}
						if pageID != "" {
							if _, ok := pageStackPages[stackID][pageID]; !ok {
								return &ValidationError{
									Path:    fmt.Sprintf("%s/columns/%d/navigate/pageId", path, i),
									Message: fmt.Sprintf("page id %q is not defined in pageStack %q", pageID, stackID),
								}
							}
						}
					}
				}
			}
		}
		return nil
	}

	if err := checkFilters(contentNode, "/content"); err != nil {
		res.Errors = append(res.Errors, *err)
		return res, *err
	}

	res.Valid = true
	res.Components = componentCount
	res.Depth = maxDepthFound
	return res, nil
}

func checkNoProtoKeys(v any, path string, depth int) *ValidationError {
	if depth > MaxJSONNesting {
		return &ValidationError{
			Path:    path,
			Message: fmt.Sprintf("JSON nesting exceeds maximum depth of %d", MaxJSONNesting),
		}
	}
	switch val := v.(type) {
	case map[string]any:
		for k, item := range val {
			if k == "__proto__" || k == "prototype" || k == "constructor" {
				return &ValidationError{
					Path:    path + "/" + k,
					Message: fmt.Sprintf("forbidden property name %q", k),
				}
			}
			if err := checkNoProtoKeys(item, path+"/"+k, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range val {
			if err := checkNoProtoKeys(item, fmt.Sprintf("%s/%d", path, i), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}
