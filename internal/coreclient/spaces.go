package coreclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	HerdrAppDocName      = "herdr-app"
	HerdremSpacesDocName = "herdrem-spaces"
	HerdremSpaceLabel    = "herdrem.space"
	SpaceSourceApp       = "app"
	SpaceSourceHerdrem   = "herdrem"

	maxSpaceLabelLen = 120
	maxManagedSpaces = 200
	docSetMaxRetries = 3
)

type herdremSpaceRecord struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Cwd   string `json:"cwd,omitempty"`
	Order int    `json:"order"`
}

type herdremSpacesDoc struct {
	Version int                  `json:"version"`
	Spaces  []herdremSpaceRecord `json:"spaces"`
}

type managedLayout struct {
	spaces     []herdremSpaceRecord
	byID       map[string]herdremSpaceRecord
	byCwd      map[string]herdremSpaceRecord // cleaned cwd -> lowest-order space
	docVersion uint64
}

func normalizeSpaceCwd(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	return filepath.Clean(s)
}

func cleanSpaceLabel(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: space name is required", ErrSpaceInvalid)
	}
	if len(s) > maxSpaceLabelLen {
		return "", fmt.Errorf("%w: space name exceeds %d characters", ErrSpaceInvalid, maxSpaceLabelLen)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: space name contains control characters", ErrSpaceInvalid)
		}
	}
	return s, nil
}

func spaceSlug(label string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(label) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case !prevDash && b.Len() > 0:
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 20 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "space"
	}
	return out
}

func newManagedSpaceID(label string, existing map[string]struct{}) string {
	slug := spaceSlug(label)
	var buf [3]byte
	for i := 0; i < 8; i++ {
		_, _ = rand.Read(buf[:])
		id := "hr-" + slug + "-" + hex.EncodeToString(buf[:])
		if _, dup := existing[id]; !dup {
			return id
		}
	}
	return fmt.Sprintf("hr-%s-%d", slug, time.Now().UnixNano())
}

func defaultSpaceLabelForCwd(cwd string) string {
	clean := normalizeSpaceCwd(cwd)
	if clean == "" {
		return "default"
	}
	base := filepath.Base(clean)
	if base == "" || base == "." || base == "/" {
		return clean
	}
	if len(base) > maxSpaceLabelLen {
		return base[:maxSpaceLabelLen]
	}
	return base
}

func parseHerdremSpacesDoc(raw json.RawMessage) []herdremSpaceRecord {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var doc herdremSpacesDoc
	if err := json.Unmarshal(trimmed, &doc); err != nil || doc.Version != 1 {
		return nil
	}
	seen := make(map[string]struct{}, len(doc.Spaces))
	out := make([]herdremSpaceRecord, 0, len(doc.Spaces))
	for _, rec := range doc.Spaces {
		id := strings.TrimSpace(rec.ID)
		label := strings.TrimSpace(rec.Label)
		if id == "" || label == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, herdremSpaceRecord{
			ID:    id,
			Label: label,
			Cwd:   normalizeSpaceCwd(rec.Cwd),
			Order: rec.Order,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Order != out[j].Order {
			return out[i].Order < out[j].Order
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func buildManagedLayout(records []herdremSpaceRecord, docVersion uint64) managedLayout {
	sorted := make([]herdremSpaceRecord, len(records))
	copy(sorted, records)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Order != sorted[j].Order {
			return sorted[i].Order < sorted[j].Order
		}
		return sorted[i].ID < sorted[j].ID
	})
	byID := make(map[string]herdremSpaceRecord, len(sorted))
	byCwd := make(map[string]herdremSpaceRecord, len(sorted))
	for _, rec := range sorted {
		byID[rec.ID] = rec
		if rec.Cwd != "" {
			if _, exists := byCwd[rec.Cwd]; !exists {
				byCwd[rec.Cwd] = rec
			}
		}
	}
	return managedLayout{
		spaces:     sorted,
		byID:       byID,
		byCwd:      byCwd,
		docVersion: docVersion,
	}
}

func cloneManagedLayout(ml managedLayout) managedLayout {
	spaces := make([]herdremSpaceRecord, len(ml.spaces))
	copy(spaces, ml.spaces)
	return managedLayout{
		spaces:     spaces,
		byID:       maps.Clone(ml.byID),
		byCwd:      maps.Clone(ml.byCwd),
		docVersion: ml.docVersion,
	}
}

func (inst *Instance) refreshManagedSpacesForMachine(ctx context.Context, machineID string) {
	if machineID == "" {
		machineID = "local"
	}
	on := ""
	if machineID != "local" {
		on = machineID
	}
	docCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	res, err := inst.client.GetDoc(docCtx, HerdremSpacesDocName, on)
	cancel()
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		// Transient read error: retain previous managed spaces if present.
		return
	}
	records := parseHerdremSpacesDoc(res.Value)
	if len(records) == 0 {
		inst.managedLayouts[machineID] = buildManagedLayout(nil, res.Version)
	} else {
		inst.managedLayouts[machineID] = buildManagedLayout(records, res.Version)
	}
	inst.rebuildMergedLayoutsLocked()
}

// ensureDefaultSpacesForMachine automatically creates herdrem-managed Spaces
// grouped by project directory (cwd) for live, unattributed terminals whenever
// a machine has NO herdr-app layout and the Core instance supports `doc.set`.
func (inst *Instance) ensureDefaultSpacesForMachine(ctx context.Context, machineID string) {
	if machineID == "" {
		machineID = "local"
	}
	inst.mu.RLock()
	canWrite := inst.hasDocGet && inst.hasDocSet
	appLayout := inst.layouts[machineID]
	hasAppSpaces := len(appLayout.spaceMap) > 0
	managed := inst.managedLayouts[machineID]
	var missingCwds []string
	seenCwd := make(map[string]struct{})
	if canWrite && !hasAppSpaces {
		for _, t := range inst.terminals {
			if strings.EqualFold(t.State, "finished") {
				continue
			}
			tm, _ := SplitMachineAddress(t.Address)
			if tm != machineID {
				continue
			}
			// Already attributed via explicit herdrem.space label that still exists.
			if t.Labels != nil {
				if sid := strings.TrimSpace(t.Labels[HerdremSpaceLabel]); sid != "" {
					if _, ok := managed.byID[sid]; ok {
						continue
					}
				}
			}
			baseCwd := normalizeSpaceCwd(t.Cwd)
			if baseCwd == "" && t.Foreground != nil {
				baseCwd = normalizeSpaceCwd(t.Foreground.Cwd)
			}
			if baseCwd == "" {
				continue
			}
			if _, ok := managed.byCwd[baseCwd]; ok {
				continue
			}
			if _, dup := seenCwd[baseCwd]; dup {
				continue
			}
			seenCwd[baseCwd] = struct{}{}
			missingCwds = append(missingCwds, baseCwd)
		}
	}
	inst.mu.RUnlock()

	if len(missingCwds) == 0 {
		return
	}
	sort.Strings(missingCwds)
	_ = inst.mutateManagedSpaces(ctx, machineID, func(records *[]herdremSpaceRecord) (bool, error) {
		existingIDs := make(map[string]struct{}, len(*records))
		existingCwds := make(map[string]struct{}, len(*records))
		maxOrder := -1
		for _, r := range *records {
			existingIDs[r.ID] = struct{}{}
			if r.Cwd != "" {
				existingCwds[r.Cwd] = struct{}{}
			}
			if r.Order > maxOrder {
				maxOrder = r.Order
			}
		}
		changed := false
		for _, cwd := range missingCwds {
			if _, exists := existingCwds[cwd]; exists {
				continue
			}
			if len(*records) >= maxManagedSpaces {
				break
			}
			label := defaultSpaceLabelForCwd(cwd)
			id := newManagedSpaceID(label, existingIDs)
			existingIDs[id] = struct{}{}
			existingCwds[cwd] = struct{}{}
			maxOrder++
			*records = append(*records, herdremSpaceRecord{
				ID:    id,
				Label: label,
				Cwd:   cwd,
				Order: maxOrder,
			})
			changed = true
		}
		return changed, nil
	})
}

func (inst *Instance) mutateManagedSpaces(
	ctx context.Context,
	machineID string,
	mutate func(records *[]herdremSpaceRecord) (bool, error),
) error {
	if machineID == "" {
		machineID = "local"
	}
	inst.mu.RLock()
	canManage := inst.hasDocGet && inst.hasDocSet
	inst.mu.RUnlock()
	if !canManage {
		return ErrSpaceUnsupported
	}
	on := ""
	if machineID != "local" {
		on = machineID
	}

	for attempt := 0; attempt < docSetMaxRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		res, err := inst.client.GetDoc(ctx, HerdremSpacesDocName, on)
		if err != nil {
			return err
		}
		records := parseHerdremSpacesDoc(res.Value)
		changed, merr := mutate(&records)
		if merr != nil {
			return merr
		}
		if !changed {
			inst.mu.Lock()
			inst.managedLayouts[machineID] = buildManagedLayout(records, res.Version)
			inst.rebuildMergedLayoutsLocked()
			inst.mu.Unlock()
			return nil
		}
		doc := herdremSpacesDoc{Version: 1, Spaces: records}
		setRes, err := inst.client.SetDoc(ctx, HerdremSpacesDocName, on, doc, res.Version)
		if err == nil {
			inst.mu.Lock()
			inst.managedLayouts[machineID] = buildManagedLayout(records, setRes.Version)
			inst.rebuildMergedLayoutsLocked()
			inst.mu.Unlock()
			return nil
		}
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && rpcErr.Kind() == "conflict" && attempt+1 < docSetMaxRetries {
			continue
		}
		return err
	}
	return fmt.Errorf("doc.set conflict after %d retries", docSetMaxRetries)
}

func (inst *Instance) isAppSpaceLocked(machineID, spaceID string) bool {
	ml, ok := inst.layouts[machineID]
	if !ok {
		return false
	}
	_, exists := ml.spaceMap[spaceID]
	return exists
}

// CreateSpace creates a new herdrem-managed Space in `doc("herdrem-spaces")`.
func (m *Manager) CreateSpace(ctx context.Context, instanceID, machineID, label, cwd string) (SpaceInfo, uint64, error) {
	inst, ok := m.InstanceByID(instanceID)
	if !ok {
		return SpaceInfo{}, 0, fmt.Errorf("%w: unknown core instance %q", ErrSpaceNotFound, instanceID)
	}
	cleanLabel, err := cleanSpaceLabel(label)
	if err != nil {
		return SpaceInfo{}, 0, err
	}
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		machineID = "local"
	}
	cleanCwd := normalizeSpaceCwd(cwd)
	if cleanCwd != "" {
		on := ""
		if machineID != "local" {
			on = machineID
		}
		if err := inst.AllowedCwdForRun(ctx, on, cleanCwd); err != nil {
			return SpaceInfo{}, 0, fmt.Errorf("%w: %v", ErrSpaceInvalid, err)
		}
	}

	var created herdremSpaceRecord
	err = inst.mutateManagedSpaces(ctx, machineID, func(records *[]herdremSpaceRecord) (bool, error) {
		if len(*records) >= maxManagedSpaces {
			return false, fmt.Errorf("%w: maximum number of spaces reached", ErrSpaceInvalid)
		}
		existing := make(map[string]struct{}, len(*records))
		maxOrder := -1
		for _, r := range *records {
			existing[r.ID] = struct{}{}
			if r.Order > maxOrder {
				maxOrder = r.Order
			}
		}
		inst.mu.RLock()
		for appID := range inst.layouts[machineID].spaceMap {
			existing[appID] = struct{}{}
		}
		inst.mu.RUnlock()

		created = herdremSpaceRecord{
			ID:    newManagedSpaceID(cleanLabel, existing),
			Label: cleanLabel,
			Cwd:   cleanCwd,
			Order: maxOrder + 1,
		}
		*records = append(*records, created)
		return true, nil
	})
	if err != nil {
		return SpaceInfo{}, 0, err
	}
	m.handleInstanceChange()
	ord := created.Order
	return SpaceInfo{
		InstanceID: inst.ID(),
		MachineID:  machineID,
		ID:         created.ID,
		Label:      created.Label,
		Source:     SpaceSourceHerdrem,
		Cwd:        created.Cwd,
		Order:      &ord,
	}, m.Rev(), nil
}

// RenameSpace updates the label of a herdrem-managed Space. Rejects herdr-app Spaces.
func (m *Manager) RenameSpace(ctx context.Context, instanceID, machineID, spaceID, label string) (uint64, error) {
	inst, ok := m.InstanceByID(instanceID)
	if !ok {
		return 0, fmt.Errorf("%w: unknown core instance %q", ErrSpaceNotFound, instanceID)
	}
	cleanLabel, err := cleanSpaceLabel(label)
	if err != nil {
		return 0, err
	}
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		machineID = "local"
	}
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return 0, fmt.Errorf("%w: space_id is required", ErrSpaceInvalid)
	}
	inst.mu.RLock()
	isApp := inst.isAppSpaceLocked(machineID, spaceID)
	inst.mu.RUnlock()
	if isApp {
		return 0, ErrSpaceReadOnly
	}

	err = inst.mutateManagedSpaces(ctx, machineID, func(records *[]herdremSpaceRecord) (bool, error) {
		for i := range *records {
			if (*records)[i].ID == spaceID {
				if (*records)[i].Label == cleanLabel {
					return false, nil
				}
				(*records)[i].Label = cleanLabel
				return true, nil
			}
		}
		return false, fmt.Errorf("%w: %q", ErrSpaceNotFound, spaceID)
	})
	if err != nil {
		return 0, err
	}
	m.handleInstanceChange()
	return m.Rev(), nil
}

// ReorderSpace moves a herdrem-managed Space to insertIndex within its machine.
// Rejects herdr-app Spaces.
func (m *Manager) ReorderSpace(ctx context.Context, instanceID, machineID, spaceID string, insertIndex int) (uint64, error) {
	inst, ok := m.InstanceByID(instanceID)
	if !ok {
		return 0, fmt.Errorf("%w: unknown core instance %q", ErrSpaceNotFound, instanceID)
	}
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		machineID = "local"
	}
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return 0, fmt.Errorf("%w: space_id is required", ErrSpaceInvalid)
	}
	inst.mu.RLock()
	isApp := inst.isAppSpaceLocked(machineID, spaceID)
	inst.mu.RUnlock()
	if isApp {
		return 0, ErrSpaceReadOnly
	}

	err := inst.mutateManagedSpaces(ctx, machineID, func(records *[]herdremSpaceRecord) (bool, error) {
		list := *records
		from := -1
		for i := range list {
			if list[i].ID == spaceID {
				from = i
				break
			}
		}
		if from < 0 {
			return false, fmt.Errorf("%w: %q", ErrSpaceNotFound, spaceID)
		}
		item := list[from]
		without := make([]herdremSpaceRecord, 0, len(list)-1)
		without = append(without, list[:from]...)
		without = append(without, list[from+1:]...)

		target := insertIndex
		if target < 0 {
			target = 0
		}
		if target > len(without) {
			target = len(without)
		}
		reordered := make([]herdremSpaceRecord, 0, len(list))
		reordered = append(reordered, without[:target]...)
		reordered = append(reordered, item)
		reordered = append(reordered, without[target:]...)
		for i := range reordered {
			reordered[i].Order = i
		}
		*records = reordered
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	m.handleInstanceChange()
	return m.Rev(), nil
}

// DeleteSpace removes an empty herdrem-managed Space. Rejects herdr-app Spaces
// and Spaces that still contain any session.
func (m *Manager) DeleteSpace(ctx context.Context, instanceID, machineID, spaceID string) (uint64, error) {
	inst, ok := m.InstanceByID(instanceID)
	if !ok {
		return 0, fmt.Errorf("%w: unknown core instance %q", ErrSpaceNotFound, instanceID)
	}
	machineID = strings.TrimSpace(machineID)
	if machineID == "" {
		machineID = "local"
	}
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return 0, fmt.Errorf("%w: space_id is required", ErrSpaceInvalid)
	}
	inst.mu.RLock()
	isApp := inst.isAppSpaceLocked(machineID, spaceID)
	inst.mu.RUnlock()
	if isApp {
		return 0, ErrSpaceReadOnly
	}

	// Refuse deleting a Space while any session currently belongs to it.
	for _, view := range inst.Sessions() {
		if view.MachineID == machineID && view.SpaceID == spaceID {
			return 0, ErrSpaceNotEmpty
		}
	}

	err := inst.mutateManagedSpaces(ctx, machineID, func(records *[]herdremSpaceRecord) (bool, error) {
		list := *records
		idx := -1
		for i := range list {
			if list[i].ID == spaceID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return false, fmt.Errorf("%w: %q", ErrSpaceNotFound, spaceID)
		}
		next := make([]herdremSpaceRecord, 0, len(list)-1)
		next = append(next, list[:idx]...)
		next = append(next, list[idx+1:]...)
		for i := range next {
			next[i].Order = i
		}
		*records = next
		return true, nil
	})
	if err != nil {
		return 0, err
	}
	m.handleInstanceChange()
	return m.Rev(), nil
}

// MoveSessionToSpace assigns a Core session to a herdrem-managed Space (or
// clears `herdrem.space` when spaceID is empty) via `terminal.label`.
// Sessions owned by a herdr-app layout tree cannot be moved out from herdrem.
func (m *Manager) MoveSessionToSpace(ctx context.Context, sessionID, spaceID string) (uint64, error) {
	route, ok := m.Resolve(sessionID)
	if !ok {
		return 0, fmt.Errorf("%w: unknown core session %q", ErrSpaceNotFound, sessionID)
	}
	inst := route.Instance
	spaceID = strings.TrimSpace(spaceID)

	inst.mu.RLock()
	canLabel := inst.hasTermLabel
	_, inAppLayout := inst.addrTab[route.NativeAddress]
	isTargetApp := spaceID != "" && inst.isAppSpaceLocked(route.MachineID, spaceID)
	managed := inst.managedLayouts[route.MachineID]
	_, isTargetManaged := managed.byID[spaceID]
	inst.mu.RUnlock()

	if !canLabel {
		return 0, fmt.Errorf("%w: core instance does not advertise terminal.label", ErrSpaceUnsupported)
	}
	if inAppLayout {
		return 0, fmt.Errorf("%w: session is owned by herdr-app layout", ErrSpaceReadOnly)
	}
	if spaceID != "" && !isTargetManaged && !isTargetApp {
		return 0, fmt.Errorf("%w: %q", ErrSpaceNotFound, spaceID)
	}

	labels := map[string]string{}
	if spaceID == "" {
		labels[HerdremSpaceLabel] = ""
	} else if isTargetApp {
		labels["herdr.space"] = spaceID
		labels[HerdremSpaceLabel] = ""
	} else {
		labels[HerdremSpaceLabel] = spaceID
		labels["herdr.space"] = ""
		labels["herdr.tab"] = ""
	}

	updatedTerm, err := inst.Client().SetTerminalLabels(ctx, route.NativeAddress, labels)
	if err != nil {
		return 0, err
	}
	inst.mu.Lock()
	if cur, exists := inst.terminals[route.NativeAddress]; exists {
		cur.Labels = updatedTerm.Labels
		inst.terminals[route.NativeAddress] = cur
		inst.markTermUpdatedLocked(route.NativeAddress)
	}
	inst.mu.Unlock()
	m.handleInstanceChange()
	return m.Rev(), nil
}
