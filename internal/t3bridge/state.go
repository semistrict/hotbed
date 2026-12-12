package t3bridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/semistrict/hotbed/internal/setup"
)

const (
	stateFileVersion     = 1
	maxPersistedNotified = 10000
)

type persistedState struct {
	Version               int              `json:"version"`
	Notified              map[string]int64 `json:"notified"`
	NotifiedInterventions map[string]int64 `json:"notifiedInterventions,omitempty"`
	NotifiedMemories      map[string]int64 `json:"notifiedMemories,omitempty"`
	NotifiedAgents        map[string]int64 `json:"notifiedAgents,omitempty"`
	NotifiedAgentMessages map[string]int64 `json:"notifiedAgentMessages,omitempty"`
	NotifiedCI            map[string]int64 `json:"notifiedCI,omitempty"`
	NotifiedReviews       map[string]int64 `json:"notifiedReviews,omitempty"`
}

// StateData holds all deduplication maps persisted by StateStore.
type StateData struct {
	Questions     map[int32]int64
	Interventions map[string]int64
	Memories      map[string]int64
	Agents        map[string]int64
	AgentMessages map[string]int64
	Reviews       map[string]int64
	CI            map[string]int64
}

// StateStore persists notified (questionID -> revision) entries on disk so
// bridge restarts and WebSocket reconnects never double-notify.
type StateStore struct {
	Path string
}

// DefaultStateFile returns ~/.hotbed/t3-bridge-state.json.
func DefaultStateFile() (string, error) {
	dir, err := setup.DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "t3-bridge-state.json"), nil
}

// Load reads the persisted questionID -> revision map, returning an empty map
// when the state file does not exist yet.
func (s *StateStore) Load() (map[int32]int64, error) {
	data, err := s.LoadAll()
	return data.Questions, err
}

// LoadAll reads persisted question revisions, notified command intervention
// keys ("<commandId>:<seq>" -> timestamp ms), and notified memory keys
// ("<threadId>:<memoryId>:<revision>" -> timestamp ms).
func (s *StateStore) LoadAll() (StateData, error) {
	data := StateData{
		Questions:     map[int32]int64{},
		Interventions: map[string]int64{},
		Memories:      map[string]int64{},
		Agents:        map[string]int64{},
		AgentMessages: map[string]int64{},
		Reviews:       map[string]int64{},
		CI:            map[string]int64{},
	}
	if s == nil || s.Path == "" {
		return data, nil
	}
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return data, nil
	}
	if err != nil {
		return StateData{}, fmt.Errorf("read t3-bridge state %s: %w", s.Path, err)
	}
	var doc persistedState
	if err := json.Unmarshal(b, &doc); err != nil {
		return StateData{}, fmt.Errorf("parse t3-bridge state %s: %w", s.Path, err)
	}
	for k, rev := range doc.Notified {
		id, err := strconv.ParseInt(k, 10, 32)
		if err != nil || id <= 0 || rev <= 0 {
			continue
		}
		data.Questions[int32(id)] = rev
	}
	for k, at := range doc.NotifiedInterventions {
		if k != "" && at > 0 {
			data.Interventions[k] = at
		}
	}
	for k, at := range doc.NotifiedMemories {
		if k != "" && at > 0 {
			data.Memories[k] = at
		}
	}
	for k, at := range doc.NotifiedAgents {
		if k != "" && at > 0 {
			data.Agents[k] = at
		}
	}
	for k, at := range doc.NotifiedAgentMessages {
		if k != "" && at > 0 {
			data.AgentMessages[k] = at
		}
	}
	for k, at := range doc.NotifiedCI {
		if k != "" && at > 0 {
			data.CI[k] = at
		}
	}
	for k, at := range doc.NotifiedReviews {
		if k != "" && at > 0 {
			data.Reviews[k] = at
		}
	}
	return data, nil
}

// Save atomically persists notified (questionID -> revision) to disk.
func (s *StateStore) Save(notified map[int32]int64) error {
	return s.SaveAll(StateData{Questions: notified})
}

func trimTimestampMap(src map[string]int64, limit int) map[string]int64 {
	if len(src) == 0 {
		return nil
	}
	type entry struct {
		key string
		at  int64
	}
	entries := make([]entry, 0, len(src))
	for k, at := range src {
		if k != "" && at > 0 {
			entries = append(entries, entry{key: k, at: at})
		}
	}
	if len(entries) == 0 {
		return nil
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if a.at != b.at {
			if a.at < b.at {
				return -1
			}
			return 1
		}
		if a.key < b.key {
			return -1
		}
		if a.key > b.key {
			return 1
		}
		return 0
	})
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	out := make(map[string]int64, len(entries))
	for _, e := range entries {
		out[e.key] = e.at
	}
	return out
}

// SaveAll atomically persists notified questions, command interventions, and memories to disk.
func (s *StateStore) SaveAll(data StateData) error {
	if s == nil || s.Path == "" {
		return nil
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create t3-bridge state dir %s: %w", dir, err)
	}

	ids := make([]int32, 0, len(data.Questions))
	for id, rev := range data.Questions {
		if id > 0 && rev > 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) > maxPersistedNotified {
		ids = ids[len(ids)-maxPersistedNotified:]
	}

	doc := persistedState{
		Version:               stateFileVersion,
		Notified:              make(map[string]int64, len(ids)),
		NotifiedInterventions: trimTimestampMap(data.Interventions, maxPersistedNotified),
		NotifiedMemories:      trimTimestampMap(data.Memories, maxPersistedNotified),
		NotifiedAgents:        trimTimestampMap(data.Agents, maxPersistedNotified),
		NotifiedAgentMessages: trimTimestampMap(data.AgentMessages, maxPersistedNotified),
		NotifiedReviews:       trimTimestampMap(data.Reviews, maxPersistedNotified),
		NotifiedCI:            trimTimestampMap(data.CI, maxPersistedNotified),
	}
	for _, id := range ids {
		doc.Notified[strconv.Itoa(int(id))] = data.Questions[id]
	}

	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')

	tmp, err := os.CreateTemp(dir, "t3-bridge-state.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.Path); err != nil {
		return fmt.Errorf("replace t3-bridge state %s: %w", s.Path, err)
	}
	return nil
}
