package proxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type subagentStateRecord struct {
	ConversationID string `json:"conversationId"`
	State          string `json:"state"`
	Descriptor     struct {
		TypeName string `json:"typeName"`
	} `json:"subagentDescriptor"`
}

func isCanceledSummaryState(status, terminationReason string) bool {
	if status == "CASCADE_RUN_STATUS_CANCELING" {
		return true
	}
	return status == "CASCADE_RUN_STATUS_IDLE" && terminationReason == "EXECUTOR_TERMINATION_REASON_USER_CANCELED"
}

func readSubagentStateRecords(brainBase, ownerID string) []subagentStateRecord {
	if brainBase == "" || ownerID == "" || !cascadeIDRe.MatchString(ownerID) {
		return nil
	}
	subDir := filepath.Join(brainBase, ownerID, ".system_generated", "subagents")
	entries, err := os.ReadDir(subDir)
	if err != nil || len(entries) == 0 {
		return nil
	}

	out := make([]subagentStateRecord, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, rErr := os.ReadFile(filepath.Join(subDir, entry.Name()))
		if rErr != nil || len(data) == 0 {
			continue
		}
		var rec subagentStateRecord
		if json.Unmarshal(data, &rec) != nil {
			continue
		}
		rec.State = strings.TrimSpace(rec.State)
		rec.Descriptor.TypeName = strings.TrimSpace(rec.Descriptor.TypeName)
		rec.ConversationID = strings.TrimSpace(rec.ConversationID)
		if rec.ConversationID == "" {
			rec.ConversationID = strings.TrimSuffix(entry.Name(), ".json")
		}
		if !cascadeIDRe.MatchString(rec.ConversationID) {
			continue
		}
		out = append(out, rec)
	}
	return out
}

func activeTeamworkChildrenInBrain(
	brainBase, rootID string,
	rawStatuses map[string]string,
	rawTerminationReasons map[string]string,
) []string {
	if brainBase == "" || rootID == "" || !cascadeIDRe.MatchString(rootID) {
		return nil
	}
	if isCanceledSummaryState(rawStatuses[rootID], rawTerminationReasons[rootID]) {
		return nil
	}

	topLevel := readSubagentStateRecords(brainBase, rootID)
	if len(topLevel) == 0 {
		return nil
	}

	aliveSet := make(map[string]struct{})
	for _, coord := range topLevel {
		if coord.Descriptor.TypeName != "teamwork" || coord.State != "SUBAGENT_STATE_ALIVE" {
			continue
		}
		coordID := coord.ConversationID
		if isCanceledSummaryState(rawStatuses[coordID], rawTerminationReasons[coordID]) {
			continue
		}
		for _, child := range readSubagentStateRecords(brainBase, coordID) {
			// Exclude teamwork_interviewer because interview prompt-draft confirmation
			// intentionally pauses for user approval in the root conversation.
			if child.State != "SUBAGENT_STATE_ALIVE" || child.Descriptor.TypeName == "teamwork_interviewer" {
				continue
			}
			if isCanceledSummaryState(rawStatuses[child.ConversationID], rawTerminationReasons[child.ConversationID]) {
				continue
			}
			aliveSet[child.ConversationID] = struct{}{}
		}
	}
	if len(aliveSet) == 0 {
		return nil
	}
	out := make([]string, 0, len(aliveSet))
	for id := range aliveSet {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// ActiveTeamworkChildren returns sorted conversation IDs of alive non-interviewer
// Teamwork execution children (e.g. teamwork_orchestrator / teamwork_victory_auditor)
// belonging to rootID. It reads only subagent state metadata and never conversation content.
func ActiveTeamworkChildren(
	rootID string,
	rawStatuses map[string]string,
	rawTerminationReasons map[string]string,
) []string {
	if rootID == "" || !cascadeIDRe.MatchString(rootID) {
		return nil
	}
	if isCanceledSummaryState(rawStatuses[rootID], rawTerminationReasons[rootID]) {
		return nil
	}
	for _, agDir := range antigravityHomeCandidates() {
		if alive := activeTeamworkChildrenInBrain(filepath.Join(agDir, "brain"), rootID, rawStatuses, rawTerminationReasons); len(alive) > 0 {
			return alive
		}
	}
	return nil
}

// HasActiveTeamworkExecution reports whether rootID owns a Teamwork run whose execution
// or verification subagent is still alive on disk (even when all trajectories momentarily report IDLE).
func HasActiveTeamworkExecution(
	rootID string,
	rawStatuses map[string]string,
	rawTerminationReasons map[string]string,
) bool {
	return len(ActiveTeamworkChildren(rootID, rawStatuses, rawTerminationReasons)) > 0
}
