package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// A savedPreset is a view the user named. The camera holds the position
// under the id. The name lives here, because the camera takes ASCII only
// and overwrites the position when a preset is renamed.
type savedPreset struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Approach string `json:"approach"` // the pan direction it was saved after, see mover.goTo
}

// presetStore keeps the saved presets in one small JSON file.
type presetStore struct {
	path string
	cam  interface {
		presets(ctx context.Context) ([]preset, error)
		setPreset(ctx context.Context, id int, name string, on bool) error
	}
	m *mover

	mu   sync.Mutex
	list []savedPreset
}

func (s *presetStore) load() error {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &s.list)
}

// write replaces the file in one step, so a crash cannot leave half of it.
func (s *presetStore) write() error {
	data, _ := json.MarshalIndent(s.list, "", "\t")
	if err := os.WriteFile(s.path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(s.path+".tmp", s.path)
}

func (s *presetStore) all() []savedPreset {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]savedPreset{}, s.list...)
}

func (s *presetStore) find(id int) int {
	return slices.IndexFunc(s.list, func(p savedPreset) bool { return p.ID == id })
}

func presetName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 40 || strings.ContainsFunc(name, unicode.IsControl) {
		return "", errors.New("a name has 1 to 40 characters")
	}
	return name, nil
}

// add stores the current view under a free id.
func (s *presetStore) add(ctx context.Context, name string) error {
	name, err := presetName(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Ids taken on the camera by someone else, such as the Reolink app,
	// are left alone.
	taken, err := s.cam.presets(ctx)
	if err != nil {
		return err
	}
	id := 1
	for slices.ContainsFunc(taken, func(p preset) bool { return p.ID == id }) || s.find(id) >= 0 {
		id++
	}
	if id > maxPresets {
		return errors.New("the camera has no free preset left")
	}
	if err := s.cam.setPreset(ctx, id, "judasz", true); err != nil {
		return err
	}
	s.list = append(s.list, savedPreset{id, name, s.m.panned()})
	return s.write()
}

func (s *presetStore) rename(id int, name string) error {
	name, err := presetName(name)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.find(id)
	if i < 0 {
		return errors.New("no such preset")
	}
	s.list[i].Name = name
	return s.write()
}

func (s *presetStore) remove(ctx context.Context, id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.find(id)
	if i < 0 {
		return errors.New("no such preset")
	}
	if err := s.cam.setPreset(ctx, id, "", false); err != nil {
		return err
	}
	s.list = slices.Delete(s.list, i, i+1)
	return s.write()
}

func (s *presetStore) goTo(ctx context.Context, id int) error {
	s.mu.Lock()
	i := s.find(id)
	if i < 0 {
		s.mu.Unlock()
		return errors.New("no such preset")
	}
	approach := s.list[i].Approach
	s.mu.Unlock()
	return s.m.goTo(ctx, id, approach)
}
