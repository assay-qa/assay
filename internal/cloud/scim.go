package cloud

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	SCIMSchemaUser         = "urn:ietf:params:scim:schemas:core:2.0:User"
	SCIMSchemaGroup        = "urn:ietf:params:scim:schemas:core:2.0:Group"
	SCIMSchemaListResponse = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	SCIMSchemaPatchOp      = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
)

// SCIMEmail mirrors SCIM v2 User email entries.
type SCIMEmail struct {
	Value   string `json:"value"`
	Primary bool   `json:"primary,omitempty"`
}

// SCIMMemberRef mirrors SCIM v2 Group.members or User.groups references.
type SCIMMemberRef struct {
	Value   string `json:"value"`
	Display string `json:"display,omitempty"`
	Type    string `json:"type,omitempty"`
}

// SCIMUser represents a provisioned enterprise directory user scoped to TenantID (SRS-026).
type SCIMUser struct {
	Schemas     []string        `json:"schemas,omitempty"`
	ID          string          `json:"id"`
	ExternalID  string          `json:"externalId,omitempty"`
	TenantID    string          `json:"tenantId"`
	UserName    string          `json:"userName"`
	DisplayName string          `json:"displayName,omitempty"`
	Email       string          `json:"email,omitempty"`
	Emails      []SCIMEmail     `json:"emails,omitempty"`
	Active      bool            `json:"active"`
	Groups      []SCIMMemberRef `json:"groups,omitempty"`
	Role        string          `json:"role,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
}

// SCIMGroup represents a SCIM v2 group synchronized from Okta/Entra/IdP with optional RBAC mapping.
type SCIMGroup struct {
	Schemas     []string        `json:"schemas,omitempty"`
	ID          string          `json:"id"`
	ExternalID  string          `json:"externalId,omitempty"`
	TenantID    string          `json:"tenantId"`
	DisplayName string          `json:"displayName"`
	Members     []SCIMMemberRef `json:"members,omitempty"`
	MappedRole  string          `json:"mappedRole,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
}

// SCIMPatchOperation models RFC 7644 PatchOp entries.
type SCIMPatchOperation struct {
	Op    string `json:"op"`
	Path  string `json:"path,omitempty"`
	Value any    `json:"value,omitempty"`
}

// SCIMPatchRequest models RFC 7644 PATCH payloads for /scim/v2/Users/{id} and /scim/v2/Groups/{id}.
type SCIMPatchRequest struct {
	Schemas    []string             `json:"schemas,omitempty"`
	Operations []SCIMPatchOperation `json:"Operations"`
}

// SCIMListResponse models RFC 7644 ListResponse payloads.
type SCIMListResponse struct {
	Schemas      []string `json:"schemas"`
	TotalResults int      `json:"totalResults"`
	StartIndex   int      `json:"startIndex"`
	ItemsPerPage int      `json:"itemsPerPage"`
	Resources    any      `json:"Resources"`
}

type tenantSCIMBucket struct {
	seq          int
	users        map[string]*SCIMUser
	bySubject    map[string]string // lower(userName/email/externalId) -> userID
	groups       map[string]*SCIMGroup
	byGroupName  map[string]string
	groupRoleMap map[string]string // lower(groupDisplayName) -> canonical RBAC role
}

func newTenantSCIMBucket() *tenantSCIMBucket {
	return &tenantSCIMBucket{
		users:        make(map[string]*SCIMUser),
		bySubject:    make(map[string]string),
		groups:       make(map[string]*SCIMGroup),
		byGroupName:  make(map[string]string),
		groupRoleMap: make(map[string]string),
	}
}

// SCIMDirectory manages tenant-partitioned SCIM v2 users, groups, group-to-role resolution,
// and immediate deprovisioning state for SRS-026.
type SCIMDirectory struct {
	mu      sync.RWMutex
	tenants map[string]*tenantSCIMBucket
	nowFn   func() time.Time
}

// NewSCIMDirectory constructs an empty multi-tenant SCIM v2 directory.
func NewSCIMDirectory(nowFn func() time.Time) *SCIMDirectory {
	return &SCIMDirectory{
		tenants: make(map[string]*tenantSCIMBucket),
		nowFn:   nowFn,
	}
}

func (d *SCIMDirectory) now() time.Time {
	if d.nowFn != nil {
		return d.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (d *SCIMDirectory) bucketLocked(tenantID string) (*tenantSCIMBucket, error) {
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return nil, &CloudError{Code: ErrCodeTenantRequired, HTTPStatus: http.StatusBadRequest, Message: "tenantId is required"}
	}
	b, ok := d.tenants[tid]
	if !ok {
		b = newTenantSCIMBucket()
		d.tenants[tid] = b
	}
	return b, nil
}

// SetGroupRoleMap configures tenant group-display-name -> canonical RBAC role mappings.
func (d *SCIMDirectory) SetGroupRoleMap(tenantID string, mapping map[string]string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.bucketLocked(tenantID)
	if err != nil {
		return err
	}
	for k, v := range mapping {
		if norm, ok := NormalizeRole(v); ok {
			b.groupRoleMap[strings.ToLower(strings.TrimSpace(k))] = norm
		}
	}
	for _, g := range b.groups {
		if mapped, ok := b.groupRoleMap[strings.ToLower(strings.TrimSpace(g.DisplayName))]; ok {
			g.MappedRole = mapped
		}
	}
	for _, u := range b.users {
		d.recomputeUserRoleLocked(b, u)
	}
	return nil
}

// CreateUser provisions a new SCIM v2 user in tenantID.
func (d *SCIMDirectory) CreateUser(tenantID string, in SCIMUser) (SCIMUser, error) {
	if strings.TrimSpace(in.UserName) == "" && strings.TrimSpace(in.Email) == "" {
		return SCIMUser{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "SCIM userName or email is required"}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.bucketLocked(tenantID)
	if err != nil {
		return SCIMUser{}, err
	}
	now := d.now()
	u := normalizeSCIMUserInput(tenantID, in)
	if u.ID == "" {
		b.seq++
		u.ID = fmt.Sprintf("scim_usr_%d", b.seq)
	}
	if _, exists := b.users[u.ID]; exists {
		return SCIMUser{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusConflict, Message: "SCIM user already exists"}
	}
	if key := strings.ToLower(u.UserName); key != "" {
		if prevID, exists := b.bySubject[key]; exists && prevID != u.ID {
			return SCIMUser{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusConflict, Message: "duplicate SCIM userName"}
		}
	}
	// Default Active true when omitted on User creation payloads unless explicitly false was intended?
	// Standard JSON bool defaults to false; callers passing SCIMUser via REST set "active":true,
	// or if omitted in JSON, honor Active field as decoded while preserving explicit false.
	u.CreatedAt = now
	u.UpdatedAt = now
	b.users[u.ID] = &u
	d.indexUserLocked(b, &u)
	d.recomputeUserRoleLocked(b, &u)
	return cloneSCIMUser(&u), nil
}

// GetUser retrieves a SCIM user by ID scoped to tenantID.
func (d *SCIMDirectory) GetUser(tenantID, userID string) (SCIMUser, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	b := d.tenants[strings.TrimSpace(tenantID)]
	if b == nil {
		return SCIMUser{}, false
	}
	u := b.users[strings.TrimSpace(userID)]
	if u == nil {
		return SCIMUser{}, false
	}
	return cloneSCIMUser(u), true
}

// ListUsers returns all SCIM users scoped to tenantID.
func (d *SCIMDirectory) ListUsers(tenantID string) []SCIMUser {
	d.mu.RLock()
	defer d.mu.RUnlock()
	b := d.tenants[strings.TrimSpace(tenantID)]
	if b == nil {
		return nil
	}
	out := make([]SCIMUser, 0, len(b.users))
	for _, u := range b.users {
		out = append(out, cloneSCIMUser(u))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ReplaceUser updates an entire SCIMUser record (PUT /scim/v2/Users/{id}).
func (d *SCIMDirectory) ReplaceUser(tenantID, userID string, in SCIMUser) (SCIMUser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.bucketLocked(tenantID)
	if err != nil {
		return SCIMUser{}, err
	}
	existing := b.users[strings.TrimSpace(userID)]
	if existing == nil {
		return SCIMUser{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "SCIM user not found"}
	}
	updated := normalizeSCIMUserInput(tenantID, in)
	updated.ID = existing.ID
	updated.CreatedAt = existing.CreatedAt
	updated.UpdatedAt = d.now()
	if len(updated.Groups) == 0 && len(existing.Groups) > 0 {
		updated.Groups = append([]SCIMMemberRef(nil), existing.Groups...)
	}
	b.users[existing.ID] = &updated
	d.indexUserLocked(b, &updated)
	d.recomputeUserRoleLocked(b, &updated)
	return cloneSCIMUser(&updated), nil
}

// PatchUser applies RFC 7644 PatchOp updates (e.g., active=false deprovisioning or role updates).
func (d *SCIMDirectory) PatchUser(tenantID, userID string, patch SCIMPatchRequest) (SCIMUser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.bucketLocked(tenantID)
	if err != nil {
		return SCIMUser{}, err
	}
	u := b.users[strings.TrimSpace(userID)]
	if u == nil {
		return SCIMUser{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "SCIM user not found"}
	}
	for _, op := range patch.Operations {
		verb := strings.ToLower(strings.TrimSpace(op.Op))
		if verb != "replace" && verb != "add" && verb != "remove" {
			return SCIMUser{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: fmt.Sprintf("unsupported SCIM patch op %q", op.Op)}
		}
		path := strings.ToLower(strings.TrimSpace(op.Path))
		switch path {
		case "active":
			if val, ok := op.Value.(bool); ok {
				u.Active = val
			}
		case "displayname":
			if val, ok := op.Value.(string); ok {
				u.DisplayName = strings.TrimSpace(val)
			}
		case "role":
			if val, ok := op.Value.(string); ok {
				if norm, okRole := NormalizeRole(val); okRole {
					u.Role = norm
				}
			}
		case "":
			if obj, ok := op.Value.(map[string]any); ok {
				if v, has := obj["active"]; has {
					if bval, okB := v.(bool); okB {
						u.Active = bval
					}
				}
				if v, has := obj["displayName"]; has {
					if sval, okS := v.(string); okS {
						u.DisplayName = strings.TrimSpace(sval)
					}
				}
				if v, has := obj["role"]; has {
					if sval, okS := v.(string); okS {
						if norm, okRole := NormalizeRole(sval); okRole {
							u.Role = norm
						}
					}
				}
			}
		}
	}
	u.UpdatedAt = d.now()
	d.recomputeUserRoleLocked(b, u)
	return cloneSCIMUser(u), nil
}

// DeleteUser removes a SCIM user from tenantID.
func (d *SCIMDirectory) DeleteUser(tenantID, userID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.bucketLocked(tenantID)
	if err != nil {
		return err
	}
	uid := strings.TrimSpace(userID)
	u := b.users[uid]
	if u == nil {
		return &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "SCIM user not found"}
	}
	delete(b.users, uid)
	for k, mappedID := range b.bySubject {
		if mappedID == uid {
			delete(b.bySubject, k)
		}
	}
	for _, g := range b.groups {
		filtered := g.Members[:0]
		for _, m := range g.Members {
			if m.Value != uid {
				filtered = append(filtered, m)
			}
		}
		g.Members = filtered
	}
	return nil
}

// CreateGroup provisions a SCIM v2 group and reconciles member roles.
func (d *SCIMDirectory) CreateGroup(tenantID string, in SCIMGroup) (SCIMGroup, error) {
	if strings.TrimSpace(in.DisplayName) == "" {
		return SCIMGroup{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusBadRequest, Message: "SCIM group displayName is required"}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.bucketLocked(tenantID)
	if err != nil {
		return SCIMGroup{}, err
	}
	now := d.now()
	g := SCIMGroup{
		Schemas:     []string{SCIMSchemaGroup},
		ID:          strings.TrimSpace(in.ID),
		ExternalID:  strings.TrimSpace(in.ExternalID),
		TenantID:    tenantID,
		DisplayName: strings.TrimSpace(in.DisplayName),
		Members:     append([]SCIMMemberRef(nil), in.Members...),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if norm, ok := NormalizeRole(in.MappedRole); ok {
		g.MappedRole = norm
		b.groupRoleMap[strings.ToLower(g.DisplayName)] = norm
	} else if mapped, ok := b.groupRoleMap[strings.ToLower(g.DisplayName)]; ok {
		g.MappedRole = mapped
	}
	if g.ID == "" {
		b.seq++
		g.ID = fmt.Sprintf("scim_grp_%d", b.seq)
	}
	if _, exists := b.groups[g.ID]; exists {
		return SCIMGroup{}, &CloudError{Code: ErrCodeBadRequest, HTTPStatus: http.StatusConflict, Message: "SCIM group already exists"}
	}
	b.groups[g.ID] = &g
	b.byGroupName[strings.ToLower(g.DisplayName)] = g.ID
	d.syncGroupMembershipsLocked(b, &g)
	return cloneSCIMGroup(&g), nil
}

// GetGroup retrieves a SCIM group by ID.
func (d *SCIMDirectory) GetGroup(tenantID, groupID string) (SCIMGroup, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	b := d.tenants[strings.TrimSpace(tenantID)]
	if b == nil {
		return SCIMGroup{}, false
	}
	g := b.groups[strings.TrimSpace(groupID)]
	if g == nil {
		return SCIMGroup{}, false
	}
	return cloneSCIMGroup(g), true
}

// ListGroups returns all SCIM groups for tenantID.
func (d *SCIMDirectory) ListGroups(tenantID string) []SCIMGroup {
	d.mu.RLock()
	defer d.mu.RUnlock()
	b := d.tenants[strings.TrimSpace(tenantID)]
	if b == nil {
		return nil
	}
	out := make([]SCIMGroup, 0, len(b.groups))
	for _, g := range b.groups {
		out = append(out, cloneSCIMGroup(g))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// PatchGroup updates group members or displayName and recalculates effective member RBAC roles.
func (d *SCIMDirectory) PatchGroup(tenantID, groupID string, patch SCIMPatchRequest) (SCIMGroup, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.bucketLocked(tenantID)
	if err != nil {
		return SCIMGroup{}, err
	}
	g := b.groups[strings.TrimSpace(groupID)]
	if g == nil {
		return SCIMGroup{}, &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "SCIM group not found"}
	}
	for _, op := range patch.Operations {
		verb := strings.ToLower(strings.TrimSpace(op.Op))
		path := strings.ToLower(strings.TrimSpace(op.Path))
		switch path {
		case "displayname":
			if val, ok := op.Value.(string); ok && strings.TrimSpace(val) != "" {
				g.DisplayName = strings.TrimSpace(val)
				if mapped, okMap := b.groupRoleMap[strings.ToLower(g.DisplayName)]; okMap {
					g.MappedRole = mapped
				}
			}
		case "mappedrole":
			if val, ok := op.Value.(string); ok {
				if norm, okRole := NormalizeRole(val); okRole {
					g.MappedRole = norm
					b.groupRoleMap[strings.ToLower(g.DisplayName)] = norm
				}
			}
		case "members", "":
			if path == "" && op.Path == "" {
				if obj, ok := op.Value.(map[string]any); ok {
					if rawMembers, has := obj["members"]; has {
						refs := decodeSCIMMemberRefs(rawMembers)
						g.Members = applyMemberPatch(g.Members, verb, refs)
					}
					if val, has := obj["displayName"].(string); has && strings.TrimSpace(val) != "" {
						g.DisplayName = strings.TrimSpace(val)
					}
					if val, has := obj["mappedRole"].(string); has {
						if norm, okRole := NormalizeRole(val); okRole {
							g.MappedRole = norm
							b.groupRoleMap[strings.ToLower(g.DisplayName)] = norm
						}
					}
					continue
				}
			}
			refs := decodeSCIMMemberRefs(op.Value)
			g.Members = applyMemberPatch(g.Members, verb, refs)
		default:
			if strings.HasPrefix(path, "members[value eq ") {
				targetID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(path, "members[value eq "), "]"))
				targetID = strings.Trim(targetID, `"'`)
				if verb == "remove" && targetID != "" {
					g.Members = applyMemberPatch(g.Members, "remove", []SCIMMemberRef{{Value: targetID}})
				}
			}
		}
	}
	g.UpdatedAt = d.now()
	d.syncGroupMembershipsLocked(b, g)
	return cloneSCIMGroup(g), nil
}

// DeleteGroup removes a SCIM group and recalculates affected users' RBAC roles.
func (d *SCIMDirectory) DeleteGroup(tenantID, groupID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.bucketLocked(tenantID)
	if err != nil {
		return err
	}
	gid := strings.TrimSpace(groupID)
	g := b.groups[gid]
	if g == nil {
		return &CloudError{Code: ErrCodeNotFound, HTTPStatus: http.StatusNotFound, Message: "SCIM group not found"}
	}
	delete(b.groups, gid)
	delete(b.byGroupName, strings.ToLower(g.DisplayName))
	for _, u := range b.users {
		d.recomputeUserRoleLocked(b, u)
	}
	return nil
}

// ResolveSubject checks whether subject (userName/email/userID) exists in SCIM for tenantID
// and returns their active status, current effective role, and current group display names.
func (d *SCIMDirectory) ResolveSubject(tenantID, subject string) (user SCIMUser, found bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	b := d.tenants[strings.TrimSpace(tenantID)]
	if b == nil {
		return SCIMUser{}, false
	}
	key := strings.ToLower(strings.TrimSpace(subject))
	if key == "" {
		return SCIMUser{}, false
	}
	if u := b.users[strings.TrimSpace(subject)]; u != nil {
		return cloneSCIMUser(u), true
	}
	if uid, ok := b.bySubject[key]; ok {
		if u := b.users[uid]; u != nil {
			return cloneSCIMUser(u), true
		}
	}
	return SCIMUser{}, false
}

func (d *SCIMDirectory) indexUserLocked(b *tenantSCIMBucket, u *SCIMUser) {
	if u.UserName != "" {
		b.bySubject[strings.ToLower(u.UserName)] = u.ID
	}
	if u.Email != "" {
		b.bySubject[strings.ToLower(u.Email)] = u.ID
	}
	if u.ExternalID != "" {
		b.bySubject[strings.ToLower(u.ExternalID)] = u.ID
	}
}

func (d *SCIMDirectory) syncGroupMembershipsLocked(b *tenantSCIMBucket, _ *SCIMGroup) {
	for _, u := range b.users {
		d.recomputeUserRoleLocked(b, u)
	}
}

func (d *SCIMDirectory) recomputeUserRoleLocked(b *tenantSCIMBucket, u *SCIMUser) {
	var memberships []SCIMMemberRef
	bestRole := ""
	for _, g := range b.groups {
		isMember := false
		for _, m := range g.Members {
			if m.Value == u.ID || strings.EqualFold(m.Value, u.UserName) || (u.Email != "" && strings.EqualFold(m.Value, u.Email)) {
				isMember = true
				break
			}
		}
		if !isMember {
			continue
		}
		memberships = append(memberships, SCIMMemberRef{
			Value:   g.ID,
			Display: g.DisplayName,
			Type:    "Group",
		})
		candidate := g.MappedRole
		if candidate == "" {
			candidate = b.groupRoleMap[strings.ToLower(g.DisplayName)]
		}
		if candidate != "" {
			bestRole = HighestRole(bestRole, candidate)
		}
	}
	sort.Slice(memberships, func(i, j int) bool { return memberships[i].Display < memberships[j].Display })
	u.Groups = memberships
	if bestRole != "" {
		u.Role = bestRole
	} else if norm, ok := NormalizeRole(u.Role); ok {
		u.Role = norm
	}
}

func normalizeSCIMUserInput(tenantID string, in SCIMUser) SCIMUser {
	email := strings.TrimSpace(in.Email)
	if email == "" && len(in.Emails) > 0 {
		for _, em := range in.Emails {
			if em.Primary && strings.TrimSpace(em.Value) != "" {
				email = strings.TrimSpace(em.Value)
				break
			}
			if email == "" && strings.TrimSpace(em.Value) != "" {
				email = strings.TrimSpace(em.Value)
			}
		}
	}
	userName := strings.TrimSpace(in.UserName)
	if userName == "" {
		userName = email
	}
	role := ""
	if norm, ok := NormalizeRole(in.Role); ok {
		role = norm
	}
	return SCIMUser{
		Schemas:     []string{SCIMSchemaUser},
		ID:          strings.TrimSpace(in.ID),
		ExternalID:  strings.TrimSpace(in.ExternalID),
		TenantID:    strings.TrimSpace(tenantID),
		UserName:    userName,
		DisplayName: strings.TrimSpace(in.DisplayName),
		Email:       email,
		Emails:      append([]SCIMEmail(nil), in.Emails...),
		Active:      in.Active,
		Groups:      append([]SCIMMemberRef(nil), in.Groups...),
		Role:        role,
	}
}

func decodeSCIMMemberRefs(v any) []SCIMMemberRef {
	items, ok := v.([]any)
	if !ok {
		if single, okMap := v.(map[string]any); okMap {
			items = []any{single}
		} else {
			return nil
		}
	}
	var refs []SCIMMemberRef
	for _, it := range items {
		m, okMap := it.(map[string]any)
		if !okMap {
			continue
		}
		val, _ := m["value"].(string)
		disp, _ := m["display"].(string)
		typ, _ := m["type"].(string)
		if strings.TrimSpace(val) != "" {
			refs = append(refs, SCIMMemberRef{
				Value:   strings.TrimSpace(val),
				Display: strings.TrimSpace(disp),
				Type:    strings.TrimSpace(typ),
			})
		}
	}
	return refs
}

func applyMemberPatch(existing []SCIMMemberRef, verb string, incoming []SCIMMemberRef) []SCIMMemberRef {
	switch verb {
	case "replace":
		return append([]SCIMMemberRef(nil), incoming...)
	case "add":
		seen := make(map[string]bool, len(existing))
		out := append([]SCIMMemberRef(nil), existing...)
		for _, m := range out {
			seen[m.Value] = true
		}
		for _, m := range incoming {
			if !seen[m.Value] {
				out = append(out, m)
				seen[m.Value] = true
			}
		}
		return out
	case "remove":
		drop := make(map[string]bool, len(incoming))
		for _, m := range incoming {
			drop[m.Value] = true
		}
		out := make([]SCIMMemberRef, 0, len(existing))
		for _, m := range existing {
			if !drop[m.Value] {
				out = append(out, m)
			}
		}
		return out
	default:
		return existing
	}
}

func cloneSCIMUser(u *SCIMUser) SCIMUser {
	cp := *u
	cp.Schemas = []string{SCIMSchemaUser}
	cp.Emails = append([]SCIMEmail(nil), u.Emails...)
	cp.Groups = append([]SCIMMemberRef(nil), u.Groups...)
	return cp
}

func cloneSCIMGroup(g *SCIMGroup) SCIMGroup {
	cp := *g
	cp.Schemas = []string{SCIMSchemaGroup}
	cp.Members = append([]SCIMMemberRef(nil), g.Members...)
	return cp
}
