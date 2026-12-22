// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// snapshotVersion is bumped when the on-disk format changes incompatibly.
const snapshotVersion = 1

type snapshotFile struct {
	Version  int               `json:"version"`
	Taken    time.Time         `json:"taken"`
	Clusters []snapshotCluster `json:"clusters"`
}

type snapshotCluster struct {
	ID         string              `json:"id"`
	Affiliates []snapshotAffiliate `json:"affiliates"`
}

type snapshotAffiliate struct {
	ID string `json:"id"`
	// Data and DataExpires are omitted when the affiliate has no data.
	Data        []byte             `json:"data,omitempty"`
	DataExpires time.Time          `json:"dataExpires,omitzero"`
	Endpoints   []snapshotEndpoint `json:"endpoints,omitempty"`
}

type snapshotEndpoint struct {
	Data    []byte    `json:"data"`
	Expires time.Time `json:"expires"`
}

// WriteSnapshot writes all affiliates with their expiration times to w as JSON.
// Watchers are not part of the snapshot.
func (s *State) WriteSnapshot(w io.Writer) error {
	snap := snapshotFile{Version: snapshotVersion}

	s.mu.Lock()

	snap.Taken = s.now()
	snap.Clusters = make([]snapshotCluster, 0, len(s.clusters))

	for clusterID, c := range s.clusters {
		if len(c.affiliates) == 0 {
			continue
		}

		sc := snapshotCluster{ID: clusterID, Affiliates: make([]snapshotAffiliate, 0, len(c.affiliates))}

		for id, aff := range c.affiliates {
			// Stored slices are never modified in place, so sharing them here is safe.
			sa := snapshotAffiliate{ID: id, Data: aff.data, DataExpires: aff.dataExpires}

			for _, ep := range aff.endpoints {
				sa.Endpoints = append(sa.Endpoints, snapshotEndpoint{Data: ep.data, Expires: ep.expires})
			}

			sc.Affiliates = append(sc.Affiliates, sa)
		}

		snap.Clusters = append(snap.Clusters, sc)
	}

	s.mu.Unlock()

	return json.NewEncoder(w).Encode(&snap)
}

// ReadSnapshot loads affiliates from a snapshot written by WriteSnapshot into an
// empty state. Expired entries are skipped, and so are other clusters when the
// state was created with WithOnlyCluster; entries over the configured limits
// are dropped. It returns the number of restored affiliates.
//
//nolint:gocognit,gocyclo,cyclop
func (s *State) ReadSnapshot(r io.Reader) (int, error) {
	var snap snapshotFile

	if err := json.NewDecoder(r).Decode(&snap); err != nil {
		return 0, fmt.Errorf("error decoding snapshot: %w", err)
	}

	if snap.Version != snapshotVersion {
		return 0, fmt.Errorf("unsupported snapshot version %d, expected %d", snap.Version, snapshotVersion)
	}

	restored := 0

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()

	if len(s.clusters) != 0 {
		return 0, errors.New("snapshot can only be restored into an empty state")
	}

	for _, sc := range snap.Clusters {
		if s.validateID("cluster ID", sc.ID) != nil {
			continue
		}

		if s.onlyCluster != "" && sc.ID != s.onlyCluster {
			continue
		}

		if s.limits.MaxClusters > 0 && len(s.clusters) >= s.limits.MaxClusters {
			break
		}

		c := &cluster{affiliates: map[string]*affiliate{}, watchers: map[*Watcher]struct{}{}}

		for _, sa := range sc.Affiliates {
			if s.validateID("affiliate ID", sa.ID) != nil {
				continue
			}

			if s.limits.MaxAffiliatesPerCluster > 0 && len(c.affiliates) >= s.limits.MaxAffiliatesPerCluster {
				break
			}

			aff := &affiliate{}

			if !sa.DataExpires.IsZero() && sa.DataExpires.After(now) &&
				(s.limits.MaxAffiliateDataSize <= 0 || len(sa.Data) <= s.limits.MaxAffiliateDataSize) {
				aff.data = sa.Data
				if aff.data == nil {
					aff.data = []byte{}
				}

				aff.dataExpires = sa.DataExpires
			}

			for _, ep := range sa.Endpoints {
				if !ep.Expires.After(now) || len(ep.Data) == 0 {
					continue
				}

				if s.limits.MaxEndpointSize > 0 && len(ep.Data) > s.limits.MaxEndpointSize {
					continue
				}

				if s.limits.MaxEndpointsPerAffiliate > 0 && len(aff.endpoints) >= s.limits.MaxEndpointsPerAffiliate {
					break
				}

				aff.endpoints = append(aff.endpoints, endpoint{data: ep.Data, expires: ep.Expires})
			}

			if !aff.hasData() && len(aff.endpoints) == 0 {
				continue
			}

			// A snapshot written before the memory budget, or with a larger one,
			// must not bring the state over the budget: the service would run out
			// of memory again on every start.
			size := affiliateSize(sa.ID, aff.data, aff.endpoints)
			if len(c.affiliates) == 0 {
				size += clusterSize(sc.ID)
			}

			if s.checkBytes(size) != nil {
				break
			}

			s.bytes += size
			c.affiliates[sa.ID] = aff
			restored++
		}

		if len(c.affiliates) > 0 {
			s.clusters[sc.ID] = c
		}
	}

	return restored, nil
}

// SaveFile writes a snapshot to path atomically: it writes a temporary file in
// the same directory, syncs it and renames it over the target.
func (s *State) SaveFile(path string) (err error) {
	dir := filepath.Dir(path)

	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("error creating temporary snapshot file: %w", err)
	}

	defer func() {
		if err != nil {
			tmp.Close()           //nolint:errcheck
			os.Remove(tmp.Name()) //nolint:errcheck
		}
	}()

	if err = s.WriteSnapshot(tmp); err != nil {
		return fmt.Errorf("error writing snapshot: %w", err)
	}

	if err = tmp.Sync(); err != nil {
		return fmt.Errorf("error syncing snapshot: %w", err)
	}

	if err = tmp.Close(); err != nil {
		return fmt.Errorf("error closing snapshot: %w", err)
	}

	if err = os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("error renaming snapshot: %w", err)
	}

	return nil
}

// LoadFile restores the state from a snapshot file. A missing file is not an
// error: it returns zero restored affiliates.
func (s *State) LoadFile(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}

		return 0, fmt.Errorf("error opening snapshot: %w", err)
	}

	defer f.Close() //nolint:errcheck

	return s.ReadSnapshot(f)
}
