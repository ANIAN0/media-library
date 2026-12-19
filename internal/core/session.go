package core

import "context"

// Service is the single in-process facade shared by both media.exe CLI and media-desktop.exe GUI.
type Service struct {
	DataDir string
	State   *StateStore
}

// OpenService opens the per-user application data directory and persistent state database.
func OpenService() (*Service, error) {
	dataDir, err := DefaultDataDir()
	if err != nil {
		return nil, err
	}
	state, err := OpenStateStore(dataDir)
	if err != nil {
		return nil, err
	}
	return &Service{DataDir: dataDir, State: state}, nil
}

// Close releases the state database connection.
func (s *Service) Close() error {
	if s == nil || s.State == nil {
		return nil
	}
	return s.State.Close()
}

// OpenIndex opens the index store for a registered library.
func (s *Service) OpenIndex(ctx context.Context, libraryIDOrPath string, create bool) (Library, *IndexStore, error) {
	lib, err := s.State.GetLibrary(ctx, libraryIDOrPath)
	if err != nil {
		return Library{}, nil, err
	}
	idx, err := OpenIndexStore(s.DataDir, lib.ID, create)
	if err != nil {
		return lib, nil, err
	}
	return lib, idx, nil
}

// ThumbsFor returns a thumbnail cache handle for libraryID.
func (s *Service) ThumbsFor(libraryID string) *ThumbCache {
	return NewThumbCache(s.DataDir, libraryID)
}
