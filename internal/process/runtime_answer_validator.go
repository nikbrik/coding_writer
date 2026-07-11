package process

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

const runtimeGroundingPrefix = "runtime_grounding:"

var (
	runtimeURLPattern  = regexp.MustCompile(`(?i)https?://[^\s<>"']+`)
	httpMethodPattern  = regexp.MustCompile(`(?i)^\s*(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\s+`)
	curlMethodPattern  = regexp.MustCompile(`(?i)(?:^|\s)(?:-X|--request(?:=|\s+))\s*(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)(?:\s|$)`)
	curlDataPattern    = regexp.MustCompile(`(?i)(?:^|\s)(?:-d|--data|--data-raw|--data-binary|--json)(?:=|\s+)`)
	curlCommandPattern = regexp.MustCompile(`(?i)(?:^|\s)curl(?:\s|$)`)
)

type runtimeURLMention struct {
	Raw  string
	Line string
	URL  *url.URL
}

// ValidateRuntimeAnswer checks requested typed facts and HTTP examples against
// a fresh cw__provider_info result.
func ValidateRuntimeAnswer(raw string, evidence ProviderInfoResult) []string {
	if strings.TrimSpace(raw) == "" {
		if len(evidence.RequestedFacts) > 0 {
			return []string{runtimeGroundingPrefix + "empty_answer"}
		}
		return nil
	}
	errors := validateRequestedProviderFacts(raw, evidence)
	if evidence.APICapabilities == nil || len(evidence.APICapabilities.Endpoints) == 0 {
		return errors
	}

	endpoints := evidence.APICapabilities.Endpoints
	allowed := runtimeAllowedURLs(evidence)
	mentions := extractRuntimeURLMentions(raw)
	matchedEndpointIDs := map[string]bool{}
	for _, mention := range mentions {
		if !matchesRuntimeAuthority(mention.URL, allowed) {
			continue
		}
		if !matchesRuntimeScheme(mention.URL, allowed) {
			errors = append(errors, fmt.Sprintf("%sscheme_mismatch url=%q; use one of: %s", runtimeGroundingPrefix, mention.Raw, runtimeEndpointSummary(evidence)))
			continue
		}
		if mention.URL.Fragment != "" {
			errors = append(errors, fmt.Sprintf("%sunsupported_fragment url=%q", runtimeGroundingPrefix, mention.Raw))
			continue
		}

		endpoint, ok := matchingRuntimeEndpoint(mention.URL, endpoints)
		if !ok {
			if isRuntimeBaseURL(mention.URL, evidence) && mention.URL.RawQuery == "" {
				continue
			}
			errors = append(errors, fmt.Sprintf("%sunsupported_endpoint url=%q; use one of: %s", runtimeGroundingPrefix, mention.Raw, runtimeEndpointSummary(evidence)))
			continue
		}
		matchedEndpointIDs[endpoint.ID] = true
		if unsupported := unsupportedRuntimeQuery(mention.URL, endpoint.QueryParameters); len(unsupported) > 0 {
			errors = append(errors, fmt.Sprintf("%sunsupported_query url=%q parameters=%q; endpoint %s allows %q", runtimeGroundingPrefix, mention.Raw, strings.Join(unsupported, ","), endpoint.ID, strings.Join(endpoint.QueryParameters, ",")))
		}
		method := inferRuntimeHTTPMethod(mention.Line)
		if method == "GET" && curlCommandPattern.MatchString(mention.Line) && curlDataPattern.MatchString(raw) {
			method = "POST"
		}
		if method != "" && !strings.EqualFold(method, endpoint.Method) {
			errors = append(errors, fmt.Sprintf("%smethod_mismatch url=%q method=%s; endpoint %s requires %s", runtimeGroundingPrefix, mention.Raw, method, endpoint.ID, strings.ToUpper(endpoint.Method)))
		}
		if hasRuntimeRequestDetails(raw, mention.Line, method) {
			for _, header := range endpoint.RequiredHeaders {
				if !strings.Contains(strings.ToLower(raw), strings.ToLower(header)) {
					errors = append(errors, fmt.Sprintf("%smissing_header endpoint=%s required=%q", runtimeGroundingPrefix, endpoint.ID, header))
				}
			}
			if len(endpoint.RequiredJSONFields) > 0 && !hasValidRuntimeJSONObject(raw, endpoint.RequiredJSONFields) {
				errors = append(errors, fmt.Sprintf("%sinvalid_json endpoint=%s required_fields=%q", runtimeGroundingPrefix, endpoint.ID, strings.Join(endpoint.RequiredJSONFields, ",")))
			}
		}
	}
	for _, endpoint := range endpoints {
		parsed, err := url.Parse(endpoint.URL)
		if err != nil || normalizeRuntimePath(parsed.Path) == "/" || matchedEndpointIDs[endpoint.ID] || hasAbsoluteRuntimePath(mentions, parsed.Path) {
			continue
		}
		if strings.Contains(raw, parsed.Path) {
			errors = append(errors, fmt.Sprintf("%srelative_endpoint endpoint=%s path=%q; use absolute URL %s", runtimeGroundingPrefix, endpoint.ID, parsed.Path, endpoint.URL))
		}
	}
	return errors
}

func validateRequestedProviderFacts(raw string, evidence ProviderInfoResult) []string {
	requested := make(map[ProviderInfoFact]bool, len(evidence.RequestedFacts))
	for _, fact := range evidence.RequestedFacts {
		requested[fact] = true
	}
	if len(requested) == 0 {
		return nil
	}
	contains := func(value string) bool {
		return value != "" && strings.Contains(strings.ToLower(raw), strings.ToLower(value))
	}
	errors := []string{}
	if requested[ProviderFactSelectedModel] && evidence.SelectedModel != nil && !contains(evidence.SelectedModel.Model) {
		errors = append(errors, runtimeGroundingPrefix+"missing_selected_model")
	}
	if requested[ProviderFactConnection] && evidence.Connection != nil && !contains(evidence.Connection.ProviderID) && !contains(evidence.Connection.BaseURL) {
		errors = append(errors, runtimeGroundingPrefix+"missing_connection")
	}
	if requested[ProviderFactAvailableModels] && evidence.AvailableModels != nil {
		found := contains(fmt.Sprintf("total=%d", evidence.AvailableModels.Total))
		for _, model := range evidence.AvailableModels.Models {
			found = found || contains(model)
		}
		if !found {
			errors = append(errors, runtimeGroundingPrefix+"missing_available_models")
		}
	}
	if requested[ProviderFactRuntimeStatus] && evidence.RuntimeStatus != nil {
		found := contains(fmt.Sprintf("reachable=%t", evidence.RuntimeStatus.Reachable))
		for _, model := range evidence.RuntimeStatus.LoadedModels {
			found = found || contains(model)
		}
		for _, unsupported := range evidence.UnsupportedFacts {
			found = found || contains(unsupported)
		}
		if !found {
			errors = append(errors, runtimeGroundingPrefix+"missing_runtime_status")
		}
	}
	if requested[ProviderFactAPICapabilities] && evidence.APICapabilities != nil {
		found := false
		for _, endpoint := range evidence.APICapabilities.Endpoints {
			found = found || contains(endpoint.URL)
		}
		if !found {
			errors = append(errors, runtimeGroundingPrefix+"missing_api_endpoint")
		}
	}
	return errors
}

func hasRuntimeRequestDetails(raw, line, method string) bool {
	if curlCommandPattern.MatchString(line) {
		return true
	}
	return method != "" && len(extractRuntimeJSONObjects(raw)) > 0
}

func hasAbsoluteRuntimePath(mentions []runtimeURLMention, path string) bool {
	for _, mention := range mentions {
		if normalizeRuntimePath(mention.URL.Path) == normalizeRuntimePath(path) {
			return true
		}
	}
	return false
}

func extractRuntimeURLMentions(raw string) []runtimeURLMention {
	var mentions []runtimeURLMention
	for _, line := range strings.Split(raw, "\n") {
		for _, match := range runtimeURLPattern.FindAllString(line, -1) {
			trimmed := strings.TrimRight(match, ".,;:!?)]}`*_")
			parsed, err := url.Parse(trimmed)
			if err != nil || parsed.Host == "" {
				continue
			}
			mentions = append(mentions, runtimeURLMention{Raw: trimmed, Line: line, URL: parsed})
		}
	}
	return mentions
}

func runtimeAllowedURLs(evidence ProviderInfoResult) []*url.URL {
	values := []string{}
	if evidence.Connection != nil {
		values = append(values, evidence.Connection.BaseURL)
	}
	for _, endpoint := range evidence.APICapabilities.Endpoints {
		values = append(values, endpoint.URL)
	}
	allowed := make([]*url.URL, 0, len(values))
	for _, value := range values {
		parsed, err := url.Parse(strings.TrimSpace(value))
		if err == nil && parsed.Host != "" {
			allowed = append(allowed, parsed)
		}
	}
	return allowed
}

func matchesRuntimeAuthority(candidate *url.URL, allowed []*url.URL) bool {
	for _, expected := range allowed {
		if sameRuntimeAuthority(candidate, expected) {
			return true
		}
	}
	return false
}

func matchesRuntimeScheme(candidate *url.URL, allowed []*url.URL) bool {
	for _, expected := range allowed {
		if sameRuntimeAuthority(candidate, expected) && strings.EqualFold(candidate.Scheme, expected.Scheme) {
			return true
		}
	}
	return false
}

func sameRuntimeAuthority(left, right *url.URL) bool {
	return runtimeHost(left.Hostname()) == runtimeHost(right.Hostname()) && effectiveRuntimePort(left) == effectiveRuntimePort(right)
}

func runtimeHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return "loopback"
	default:
		return host
	}
}

func effectiveRuntimePort(parsed *url.URL) string {
	if port := parsed.Port(); port != "" {
		return port
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		_, port, _ := net.SplitHostPort(parsed.Host)
		return port
	}
}

func matchingRuntimeEndpoint(candidate *url.URL, endpoints []ProviderAPIEndpoint) (ProviderAPIEndpoint, bool) {
	for _, endpoint := range endpoints {
		expected, err := url.Parse(endpoint.URL)
		if err != nil {
			continue
		}
		if sameRuntimeAuthority(candidate, expected) && strings.EqualFold(candidate.Scheme, expected.Scheme) && normalizeRuntimePath(candidate.Path) == normalizeRuntimePath(expected.Path) {
			return endpoint, true
		}
	}
	return ProviderAPIEndpoint{}, false
}

func normalizeRuntimePath(path string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(path), "/")
	if trimmed == "" {
		return "/"
	}
	return trimmed
}

func isRuntimeBaseURL(candidate *url.URL, evidence ProviderInfoResult) bool {
	if evidence.Connection == nil {
		return false
	}
	expected, err := url.Parse(strings.TrimSpace(evidence.Connection.BaseURL))
	if err == nil && sameRuntimeAuthority(candidate, expected) && strings.EqualFold(candidate.Scheme, expected.Scheme) && normalizeRuntimePath(candidate.Path) == normalizeRuntimePath(expected.Path) {
		return true
	}
	return false
}

func unsupportedRuntimeQuery(candidate *url.URL, allowed []string) []string {
	allowedSet := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		allowedSet[strings.TrimSpace(key)] = true
	}
	var unsupported []string
	for key := range candidate.Query() {
		if !allowedSet[key] {
			unsupported = append(unsupported, key)
		}
	}
	sort.Strings(unsupported)
	return unsupported
}

func inferRuntimeHTTPMethod(line string) string {
	if match := httpMethodPattern.FindStringSubmatch(line); len(match) == 2 {
		return strings.ToUpper(match[1])
	}
	if match := curlMethodPattern.FindStringSubmatch(line); len(match) == 2 {
		return strings.ToUpper(match[1])
	}
	if !curlCommandPattern.MatchString(line) {
		return ""
	}
	if curlDataPattern.MatchString(line) {
		return "POST"
	}
	return "GET"
}

func runtimeEndpointSummary(evidence ProviderInfoResult) string {
	if evidence.APICapabilities == nil {
		return ""
	}
	parts := make([]string, 0, len(evidence.APICapabilities.Endpoints))
	for _, endpoint := range evidence.APICapabilities.Endpoints {
		parts = append(parts, strings.ToUpper(endpoint.Method)+" "+endpoint.URL+" ("+endpoint.Purpose+")")
	}
	return strings.Join(parts, "; ")
}

func hasValidRuntimeJSONObject(raw string, required []string) bool {
	for _, candidate := range extractRuntimeJSONObjects(raw) {
		var payload map[string]any
		if err := json.Unmarshal([]byte(candidate), &payload); err != nil {
			continue
		}
		complete := true
		for _, field := range required {
			if _, ok := payload[field]; !ok {
				complete = false
				break
			}
		}
		if complete {
			return true
		}
	}
	return false
}

func extractRuntimeJSONObjects(raw string) []string {
	objects := []string{}
	start, depth := -1, 0
	inString, escaped := false, false
	for index, ch := range raw {
		if start < 0 {
			if ch == '{' {
				start, depth = index, 1
			}
			continue
		}
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				objects = append(objects, raw[start:index+1])
				start = -1
			}
		}
	}
	return objects
}

func hasRuntimeGroundingError(errors []string) bool {
	for _, item := range errors {
		if strings.HasPrefix(item, runtimeGroundingPrefix) {
			return true
		}
	}
	return false
}
