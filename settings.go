package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type guardianSettings struct {
	SoftPercent    uint32 `json:"softPercent"`
	HardPercent    uint32 `json:"hardPercent"`
	RereadMinNoul  int    `json:"rereadMinNoul"` // percent, 1..100
	MaxRereadFiles uint32 `json:"maxRereadFiles"`
	Disabled       bool   `json:"disabled"`
}

func defaultGuardianSettings() guardianSettings {
	return guardianSettings{SoftPercent: 80, HardPercent: 90, RereadMinNoul: 50, MaxRereadFiles: 6}
}

type conversationGuardState struct {
	LastCompactionUnixMs  int64  `json:"lastCompactionUnixMs,omitempty"`
	HistoryPending        bool   `json:"historyPending,omitempty"`
	Guarded               bool   `json:"guarded,omitempty"`
	BaselineUsed          uint64 `json:"baselineUsed,omitempty"`
	SoftReminded          bool   `json:"softReminded,omitempty"`
	LastHardRequestUnixMs int64  `json:"lastHardRequestUnixMs,omitempty"`
	LastError             string `json:"lastError,omitempty"`
	LastErrorAtUnixMs     int64  `json:"lastErrorAtUnixMs,omitempty"`
	ErrorReported         bool   `json:"errorReported,omitempty"`
}

type guardianDiskState struct {
	Settings      guardianSettings                  `json:"settings"`
	Conversations map[string]conversationGuardState `json:"conversations"`
}

type guardianStore struct {
	path string
	mu   sync.Mutex
	disk guardianDiskState
}

func openGuardianStore(dataDir string) (*guardianStore, error) {
	if dataDir == "" {
		return nil, errors.New("plugin data dir is empty")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	st := &guardianStore{path: filepath.Join(dataDir, "context-guardian-state.json")}
	st.disk.Settings = defaultGuardianSettings()
	st.disk.Conversations = map[string]conversationGuardState{}
	raw, err := os.ReadFile(st.path)
	if err == nil {
		var disk guardianDiskState
		if err := json.Unmarshal(raw, &disk); err != nil {
			return nil, err
		}
		if disk.Settings.SoftPercent > 0 {
			st.disk.Settings = disk.Settings
		}
		if disk.Conversations != nil {
			st.disk.Conversations = disk.Conversations
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	st.normalizeSettings()
	return st, nil
}

func (s *guardianStore) normalizeSettings() {
	if s.disk.Settings.SoftPercent == 0 || s.disk.Settings.SoftPercent > 100 {
		s.disk.Settings.SoftPercent = 80
	}
	if s.disk.Settings.HardPercent == 0 || s.disk.Settings.HardPercent > 100 {
		s.disk.Settings.HardPercent = 90
	}
	if s.disk.Settings.HardPercent < s.disk.Settings.SoftPercent {
		s.disk.Settings.HardPercent = s.disk.Settings.SoftPercent
	}
	if s.disk.Settings.RereadMinNoul <= 0 || s.disk.Settings.RereadMinNoul > 100 {
		s.disk.Settings.RereadMinNoul = 50
	}
	if s.disk.Settings.MaxRereadFiles == 0 || s.disk.Settings.MaxRereadFiles > 12 {
		s.disk.Settings.MaxRereadFiles = 6
	}
}

func (s *guardianStore) saveLocked() error {
	s.normalizeSettings()
	raw, err := json.MarshalIndent(s.disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *guardianStore) settings() guardianSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disk.Settings
}

func (s *guardianStore) updateSettings(patch guardianSettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.disk.Settings
	if patch.SoftPercent != 0 {
		cur.SoftPercent = patch.SoftPercent
	}
	if patch.HardPercent != 0 {
		cur.HardPercent = patch.HardPercent
	}
	if patch.RereadMinNoul != 0 {
		cur.RereadMinNoul = patch.RereadMinNoul
	}
	if patch.MaxRereadFiles != 0 {
		cur.MaxRereadFiles = patch.MaxRereadFiles
	}
	cur.Disabled = patch.Disabled
	if cur.HardPercent < cur.SoftPercent {
		return errors.New("自动压缩阈值不能低于提醒阈值")
	}
	previous := s.disk.Settings
	s.disk.Settings = cur
	if err := s.saveLocked(); err != nil {
		s.disk.Settings = previous
		return err
	}
	return nil
}

func (s *guardianStore) mutateConversation(convID string, fn func(*conversationGuardState)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, existed := s.disk.Conversations[convID]
	st := previous
	fn(&st)
	if s.disk.Conversations[convID] == st {
		return nil
	}
	if st == (conversationGuardState{}) {
		delete(s.disk.Conversations, convID)
	} else {
		s.disk.Conversations[convID] = st
	}
	if err := s.saveLocked(); err != nil {
		if existed {
			s.disk.Conversations[convID] = previous
		} else {
			delete(s.disk.Conversations, convID)
		}
		return err
	}
	return nil
}

func nowMs() int64 { return time.Now().UnixMilli() }
