package app

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// Jira Cloud's half of tracker triggers: what a "Send web request" action of a
// Jira automation rule sends. Nothing else knows the format.
//
// With the body "Issue data (Jira format)" it is {issue, user, timestamp}, and
// issue is the REST API's issue: key, and fields with some hundred entries. A
// rule with custom data may send {"key": "DO-1"} or {"issue": {"key": "DO-1"}},
// and that is enough for an agent that reads Jira itself.
//
// Only the key is required and checked. Every other field is taken if it has the
// expected shape and left out if it does not: an administrator changing a field
// must not stop the runs.

// jiraIssueKeyPattern is a project key and a number. It goes into a URL and into
// queries an agent writes, so anything else is refused and never repaired.
var jiraIssueKeyPattern = regexp.MustCompile(`^([A-Z][A-Z0-9_]{1,31})-[1-9][0-9]{0,9}$`)

// jiraProjectPattern is a project key.
var jiraProjectPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,31}$`)

func decodeJiraEvent(body []byte) (trackerEvent, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		// The parser's message may quote the body, and the body is people's data.
		return trackerEvent{}, &TrackerPayloadError{Detail: "the body is not a JSON object"}
	}
	issue := root
	if raw, ok := root["issue"]; ok {
		issue = jiraObject(raw)
	}
	key := jiraString(issue["key"])
	if key == "" {
		return trackerEvent{}, &TrackerPayloadError{Detail: "the body has no issue key; " +
			`choose "Issue data (Jira format)" as the web request body, or send {"key": "{{issue.key}}"}`}
	}
	match := jiraIssueKeyPattern.FindStringSubmatch(key)
	if match == nil {
		return trackerEvent{}, &TrackerPayloadError{Detail: "the issue key is not a Jira issue key, such as DO-1"}
	}

	fields := jiraObject(issue["fields"])
	event := trackerEvent{issue: trackerIssue{
		Key:      key,
		Project:  match[1],
		Type:     jiraName(fields["issuetype"]),
		Status:   jiraName(fields["status"]),
		Priority: jiraName(fields["priority"]),
		Summary:  jiraString(fields["summary"]),
	}}
	if raw := fields["description"]; len(raw) > 0 && string(raw) != "null" {
		if event.issue.Description = jiraString(raw); event.issue.Description == "" && raw[0] != '"' {
			// The rich text document other Jira APIs use. An agent reads it.
			event.issue.Description = string(raw)
		}
	}
	if ms, err := strconv.ParseInt(strings.Trim(string(root["timestamp"]), `"`), 10, 64); err == nil && ms > 0 {
		event.ms = &ms
	}
	return event, nil
}

func jiraObject(raw json.RawMessage) map[string]json.RawMessage {
	var out map[string]json.RawMessage
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

// jiraString is raw as a string, empty when it is anything else.
func jiraString(raw json.RawMessage) string {
	var out string
	if json.Unmarshal(raw, &out) != nil {
		return ""
	}
	return out
}

// jiraName is the name of an object such as a status.
func jiraName(raw json.RawMessage) string { return jiraString(jiraObject(raw)["name"]) }
