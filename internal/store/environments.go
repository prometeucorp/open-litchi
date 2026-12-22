package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

// Canonical LeaseMode values for Environment concurrency control.
const (
	LeaseModeNone      = "none"
	LeaseModeShared    = "shared"
	LeaseModeExclusive = "exclusive"
)

// Canonical LeaseOwnerType values (L1 natively handles ""/"ssh"/"client" and
// accepts caller-defined owner strings such as "autonomous"/"automation").
const (
	LeaseOwnerNone       = ""
	LeaseOwnerSSH        = "ssh"
	LeaseOwnerClient     = "client"
	LeaseOwnerAutonomous = "autonomous"
	LeaseOwnerAutomation = "automation"
)

// EnvironmentRepo describes a checked-out repository inside an Environment.
type EnvironmentRepo struct {
	Name            string   `json:"name"`
	URL             string   `json:"url"`
	HeadRepoURL     string   `json:"head_repo_url,omitempty"`
	Branch          string   `json:"branch"`
	DefaultBranch   string   `json:"default_branch,omitempty"`
	Ref             string   `json:"ref,omitempty"`
	Path            string   `json:"path,omitempty"`
	Primary         bool     `json:"primary,omitempty"`
	Depth           int      `json:"depth,omitempty"`
	ProtectBranches []string `json:"protect_branches,omitempty"`
}

// LeaseInfo describes the current ownership / concurrency lock on an Environment.
type LeaseInfo struct {
	Mode                 string     `json:"mode"` // "none" | "shared" | "exclusive"
	OwnerType            string     `json:"owner_type"`
	OwnerID              string     `json:"owner_id"`
	ActiveSSHConnections int        `json:"active_ssh_connections"` // transient live count filled by Hub
	AcquiredAt           *time.Time `json:"acquired_at,omitempty"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
}

// LeaseConflictError is returned when acquiring a lease fails due to an existing
// incompatible lease on the target environment.
type LeaseConflictError struct {
	Current LeaseInfo
}

func (e *LeaseConflictError) Error() string {
	return fmt.Sprintf("%v: held by %s (%s, mode=%s)", ErrEnvironmentLeased, e.Current.OwnerType, e.Current.OwnerID, e.Current.Mode)
}

func (e *LeaseConflictError) Unwrap() error {
	return ErrEnvironmentLeased
}

// Environment is the first-class Layer 1 isolated sandbox/VM workspace entity.
// It carries ZERO autonomous prompt, cli_adapter, or budget state.
type Environment struct {
	ID                   string            `json:"id"`
	ProjectID            string            `json:"project_id,omitempty"`
	NodeID               string            `json:"node_id,omitempty"`
	SnapshotID           string            `json:"snapshot_id,omitempty"`
	ExternalID           string            `json:"external_id,omitempty"`
	Name                 string            `json:"name"`
	Slug                 string            `json:"slug,omitempty"`
	Provider             string            `json:"provider"`
	RuntimeType          string            `json:"runtime_type"`
	VCPU                 int               `json:"vcpu"`
	MemoryMB             int               `json:"memory_mb"`
	DiskGB               int               `json:"disk_gb"`
	VMInstanceName       string            `json:"vm_instance_name,omitempty"`
	DriverState          map[string]string `json:"driver_state,omitempty"`
	Repos                []EnvironmentRepo `json:"repos"`
	BlueprintYAML        string            `json:"blueprint_yaml,omitempty"`
	State                protocol.EnvState `json:"state"`
	ErrorMessage         string            `json:"error_message,omitempty"`
	Persistent           bool              `json:"persistent"`
	IdleTimeoutSec       int               `json:"idle_timeout_sec"`
	PublicPreviews       bool              `json:"public_previews"`
	SSHEnabled           bool              `json:"ssh_enabled"`
	SSHUser              string            `json:"ssh_user"`
	SSHPort              int               `json:"ssh_port"`
	SSHPubKeyFingerprint string            `json:"ssh_pubkey_fingerprint,omitempty"`
	SSHHostPublicKey     string            `json:"ssh_host_public_key,omitempty"`
	Lease                LeaseInfo         `json:"lease"`
	LastActivityAt       *time.Time        `json:"last_activity_at,omitempty"`
	StartedAt            *time.Time        `json:"started_at,omitempty"`
	HibernatedAt         *time.Time        `json:"hibernated_at,omitempty"`
	DestroyedAt          *time.Time        `json:"destroyed_at,omitempty"`
	CreatedAt            time.Time         `json:"created_at"`
	UpdatedAt            time.Time         `json:"updated_at"`
}

// EnvironmentFilter filters ListEnvironments queries.
type EnvironmentFilter struct {
	ProjectID        string
	NodeID           string
	State            protocol.EnvState
	ExternalID       string
	IncludeDestroyed bool
}

// EnvironmentPreview represents an HTTP Review App port exposed by an Environment.
type EnvironmentPreview struct {
	ID            string    `json:"id"`
	EnvironmentID string    `json:"environment_id"`
	Name          string    `json:"name"`
	VMPort        int       `json:"vm_port"`
	Protocol      string    `json:"protocol"`
	ReadyURL      string    `json:"ready_url,omitempty"`
	Healthy       bool      `json:"healthy"`
	Active        bool      `json:"active"`
	Path          string    `json:"path"`
	CreatedAt     time.Time `json:"created_at"`
}

// EnvironmentEvent represents an L1 infrastructure event (provisioning logs,
// state transitions, service readiness, previews, lease updates).
type EnvironmentEvent struct {
	ID            int64                 `json:"id"`
	EnvironmentID string                `json:"environment_id"`
	Seq           int64                 `json:"seq"`
	Type          protocol.EnvEventType `json:"type"`
	Payload       json.RawMessage       `json:"payload"`
	CreatedAt     time.Time             `json:"created_at"`
}

const envSelectCols = `
	id, project_id, node_id, snapshot_id, external_id, name, slug,
	provider, runtime_type, vcpu, memory_mb, disk_gb, vm_instance_name,
	driver_state_json, repos_json, blueprint_yaml, state, error_message,
	persistent, idle_timeout_sec, public_previews,
	ssh_enabled, ssh_user, ssh_port, ssh_pubkey_fingerprint, ssh_host_public_key,
	lease_owner_type, lease_owner_id, lease_mode, lease_acquired_at, lease_expires_at,
	last_activity_at, started_at, hibernated_at, destroyed_at, created_at, updated_at
`

func scanEnvironment(scanner interface{ Scan(dest ...any) error }) (*Environment, error) {
	var e Environment
	var projID, nodeID, snapID sql.NullString
	var driverStateStr, reposStr, stateStr string
	var persistentInt, publicPreviewsInt, sshEnabledInt int
	var leaseAcq, leaseExp, lastAct, startedAt, hibAt, destAt sql.NullTime

	if err := scanner.Scan(
		&e.ID, &projID, &nodeID, &snapID, &e.ExternalID, &e.Name, &e.Slug,
		&e.Provider, &e.RuntimeType, &e.VCPU, &e.MemoryMB, &e.DiskGB, &e.VMInstanceName,
		&driverStateStr, &reposStr, &e.BlueprintYAML, &stateStr, &e.ErrorMessage,
		&persistentInt, &e.IdleTimeoutSec, &publicPreviewsInt,
		&sshEnabledInt, &e.SSHUser, &e.SSHPort, &e.SSHPubKeyFingerprint, &e.SSHHostPublicKey,
		&e.Lease.OwnerType, &e.Lease.OwnerID, &e.Lease.Mode, &leaseAcq, &leaseExp,
		&lastAct, &startedAt, &hibAt, &destAt, &e.CreatedAt, &e.UpdatedAt,
	); err != nil {
		return nil, err
	}

	e.ProjectID = projID.String
	e.NodeID = nodeID.String
	e.SnapshotID = snapID.String
	e.State = protocol.EnvState(stateStr)
	e.Persistent = persistentInt != 0
	e.PublicPreviews = publicPreviewsInt != 0
	e.SSHEnabled = sshEnabledInt != 0
	if e.Lease.Mode == "" {
		e.Lease.Mode = LeaseModeNone
	}
	if strings.TrimSpace(driverStateStr) != "" && driverStateStr != "{}" {
		_ = json.Unmarshal([]byte(driverStateStr), &e.DriverState)
	}
	if strings.TrimSpace(reposStr) != "" {
		_ = json.Unmarshal([]byte(reposStr), &e.Repos)
	}
	if e.Repos == nil {
		e.Repos = []EnvironmentRepo{}
	}
	if leaseAcq.Valid {
		t := leaseAcq.Time
		e.Lease.AcquiredAt = &t
	}
	if leaseExp.Valid {
		t := leaseExp.Time
		e.Lease.ExpiresAt = &t
	}
	if lastAct.Valid {
		t := lastAct.Time
		e.LastActivityAt = &t
	}
	if startedAt.Valid {
		t := startedAt.Time
		e.StartedAt = &t
	}
	if hibAt.Valid {
		t := hibAt.Time
		e.HibernatedAt = &t
	}
	if destAt.Valid {
		t := destAt.Time
		e.DestroyedAt = &t
	}
	return &e, nil
}

func (s *Store) CreateEnvironment(ctx context.Context, env Environment) error {
	env.Slug = strings.TrimSpace(env.Slug)
	if env.Slug != "" {
		if err := ValidateEnvSlug(env.Slug); err != nil {
			return err
		}
	}
	if env.State == "" {
		env.State = protocol.EnvStateCreating
	}
	if !env.State.IsValid() {
		return fmt.Errorf("invalid environment state %q", env.State)
	}
	if env.Provider == "" {
		env.Provider = "incus"
	}
	if env.RuntimeType == "" {
		env.RuntimeType = "vm"
	}
	if env.VCPU <= 0 {
		env.VCPU = 2
	}
	if env.MemoryMB <= 0 {
		env.MemoryMB = 4096
	}
	if env.DiskGB <= 0 {
		env.DiskGB = 25
	}
	if env.SSHUser == "" {
		env.SSHUser = "litchi"
	}
	if env.SSHPort <= 0 {
		env.SSHPort = 22
	}
	if env.Lease.Mode == "" {
		env.Lease.Mode = LeaseModeNone
	}
	if env.Repos == nil {
		env.Repos = []EnvironmentRepo{}
	}

	var projID, nodeID, snapID sql.NullString
	if env.ProjectID != "" {
		projID = sql.NullString{String: env.ProjectID, Valid: true}
	}
	if env.NodeID != "" {
		nodeID = sql.NullString{String: env.NodeID, Valid: true}
	}
	if env.SnapshotID != "" {
		snapID = sql.NullString{String: env.SnapshotID, Valid: true}
	}

	driverStateB := []byte("{}")
	if len(env.DriverState) > 0 {
		driverStateB, _ = json.Marshal(env.DriverState)
	}
	reposB, _ := json.Marshal(env.Repos)

	now := time.Now().UTC()
	lastAct := now
	if env.LastActivityAt != nil {
		lastAct = env.LastActivityAt.UTC()
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO environments (
			id, project_id, node_id, snapshot_id, external_id, name, slug,
			provider, runtime_type, vcpu, memory_mb, disk_gb, vm_instance_name,
			driver_state_json, repos_json, blueprint_yaml, state, error_message,
			persistent, idle_timeout_sec, public_previews,
			ssh_enabled, ssh_user, ssh_port, ssh_pubkey_fingerprint, ssh_host_public_key,
			lease_owner_type, lease_owner_id, lease_mode, lease_acquired_at, lease_expires_at,
			last_activity_at, started_at, hibernated_at, destroyed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		env.ID, projID, nodeID, snapID, strings.TrimSpace(env.ExternalID), env.Name, env.Slug,
		env.Provider, env.RuntimeType, env.VCPU, env.MemoryMB, env.DiskGB, env.VMInstanceName,
		string(driverStateB), string(reposB), env.BlueprintYAML, string(env.State), env.ErrorMessage,
		boolToInt(env.Persistent), env.IdleTimeoutSec, boolToInt(env.PublicPreviews),
		boolToInt(env.SSHEnabled), env.SSHUser, env.SSHPort, env.SSHPubKeyFingerprint, env.SSHHostPublicKey,
		env.Lease.OwnerType, env.Lease.OwnerID, env.Lease.Mode, env.Lease.AcquiredAt, env.Lease.ExpiresAt,
		lastAct, env.StartedAt, env.HibernatedAt, env.DestroyedAt, now, now,
	)
	return mapSQLiteUniqueErr(err)
}

func (s *Store) GetEnvironment(ctx context.Context, id string) (*Environment, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+envSelectCols+` FROM environments WHERE id = ?`, id)
	env, err := scanEnvironment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return env, err
}

func (s *Store) GetEnvironmentBySlug(ctx context.Context, slug string) (*Environment, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT `+envSelectCols+`
		FROM environments
		WHERE slug = ? AND state != 'destroyed'
		ORDER BY created_at DESC
		LIMIT 1
	`, slug)
	env, err := scanEnvironment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return env, err
}

func (s *Store) GetEnvironmentByExternalID(ctx context.Context, externalID string) (*Environment, error) {
	externalID = strings.TrimSpace(externalID)
	if externalID == "" {
		return nil, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT `+envSelectCols+`
		FROM environments
		WHERE external_id = ? AND state != 'destroyed'
		ORDER BY created_at DESC
		LIMIT 1
	`, externalID)
	env, err := scanEnvironment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return env, err
}

func (s *Store) GetEnvironmentByIDOrSlug(ctx context.Context, idOrSlug string) (*Environment, error) {
	idOrSlug = strings.TrimSpace(idOrSlug)
	if idOrSlug == "" {
		return nil, ErrNotFound
	}
	env, err := s.GetEnvironment(ctx, idOrSlug)
	if err == nil || !errors.Is(err, ErrNotFound) {
		return env, err
	}
	return s.GetEnvironmentBySlug(ctx, idOrSlug)
}

func (s *Store) ListEnvironments(ctx context.Context, filter EnvironmentFilter) ([]Environment, error) {
	var where []string
	var args []any

	if filter.ProjectID != "" {
		where = append(where, `project_id = ?`)
		args = append(args, filter.ProjectID)
	}
	if filter.NodeID != "" {
		where = append(where, `node_id = ?`)
		args = append(args, filter.NodeID)
	}
	if filter.ExternalID != "" {
		where = append(where, `external_id = ?`)
		args = append(args, filter.ExternalID)
	}
	if filter.State != "" {
		where = append(where, `state = ?`)
		args = append(args, string(filter.State))
	} else if !filter.IncludeDestroyed {
		where = append(where, `state != 'destroyed'`)
	}

	query := `SELECT ` + envSelectCols + ` FROM environments`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY created_at DESC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Environment
	for rows.Next() {
		env, err := scanEnvironment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *env)
	}
	if out == nil {
		out = []Environment{}
	}
	return out, rows.Err()
}

func (s *Store) UpdateEnvironmentState(
	ctx context.Context,
	id string,
	state protocol.EnvState,
	errMsg string,
	instanceName string,
	sshHostPublicKey string,
) error {
	if !state.IsValid() {
		return fmt.Errorf("invalid environment state %q", state)
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC()
	query := `UPDATE environments SET state = ?, error_message = ?, updated_at = ?`
	args := []any{string(state), errMsg, now}

	if instanceName != "" {
		query += `, vm_instance_name = ?`
		args = append(args, instanceName)
	}
	if sshHostPublicKey != "" {
		query += `, ssh_host_public_key = ?`
		args = append(args, sshHostPublicKey)
	}
	switch state {
	case protocol.EnvStateRunning:
		query += `, started_at = COALESCE(started_at, ?), hibernated_at = NULL, last_activity_at = ?`
		args = append(args, now, now)
	case protocol.EnvStateHibernated:
		query += `, hibernated_at = ?`
		args = append(args, now)
	case protocol.EnvStateDestroyed:
		query += `, destroyed_at = ?, lease_mode = 'none', lease_owner_type = '', lease_owner_id = '', lease_acquired_at = NULL, lease_expires_at = NULL`
		args = append(args, now)
	}

	query += ` WHERE id = ?`
	args = append(args, id)

	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateEnvironmentDriverState(ctx context.Context, id, instanceName string, driverState map[string]string) error {
	b := []byte("{}")
	if len(driverState) > 0 {
		b, _ = json.Marshal(driverState)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.db.ExecContext(ctx, `
		UPDATE environments
		SET vm_instance_name = CASE WHEN ? != '' THEN ? ELSE vm_instance_name END,
		    driver_state_json = ?,
		    updated_at = ?
		WHERE id = ?
	`, instanceName, instanceName, string(b), time.Now().UTC(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateEnvironmentSSH(ctx context.Context, id, pubkeyFingerprint, hostPubKey string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.db.ExecContext(ctx, `
		UPDATE environments
		SET ssh_pubkey_fingerprint = CASE WHEN ? != '' THEN ? ELSE ssh_pubkey_fingerprint END,
		    ssh_host_public_key = CASE WHEN ? != '' THEN ? ELSE ssh_host_public_key END,
		    updated_at = ?
		WHERE id = ?
	`, pubkeyFingerprint, pubkeyFingerprint, hostPubKey, hostPubKey, time.Now().UTC(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateEnvironmentPublicPreviews(ctx context.Context, id string, public bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.db.ExecContext(ctx, `
		UPDATE environments SET public_previews = ?, updated_at = ? WHERE id = ?
	`, boolToInt(public), time.Now().UTC(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) TouchEnvironmentActivity(ctx context.Context, id string, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE environments SET last_activity_at = ?, updated_at = ? WHERE id = ?`, at, at, id)
	return err
}

func (s *Store) DeleteEnvironment(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM environments WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Atomic Concurrency Leases ---

// AcquireEnvironmentLease atomically acquires or renews a lease on envID.
func (s *Store) AcquireEnvironmentLease(
	ctx context.Context,
	envID, mode, ownerType, ownerID string,
	ttl time.Duration,
	force bool,
) (*LeaseInfo, error) {
	var acquired *LeaseInfo
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		acquired, err = AcquireEnvironmentLeaseTx(ctx, tx, envID, mode, ownerType, ownerID, ttl, force)
		return err
	})
	return acquired, err
}

// AcquireEnvironmentLeaseTx performs atomic lease acquisition inside an existing
// write transaction (used by both L1 Hub and L2 autonomous/store.CreateRunWithLease).
func AcquireEnvironmentLeaseTx(
	ctx context.Context,
	tx *sql.Tx,
	envID, mode, ownerType, ownerID string,
	ttl time.Duration,
	force bool,
) (*LeaseInfo, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != LeaseModeShared && mode != LeaseModeExclusive {
		return nil, fmt.Errorf("invalid lease mode %q (expected shared or exclusive)", mode)
	}
	ownerType = strings.TrimSpace(ownerType)
	ownerID = strings.TrimSpace(ownerID)

	var (
		stateStr string
		cur      LeaseInfo
		curAcq   sql.NullTime
		curExp   sql.NullTime
	)
	err := tx.QueryRowContext(ctx, `
		SELECT state, lease_mode, lease_owner_type, lease_owner_id, lease_acquired_at, lease_expires_at
		FROM environments
		WHERE id = ?
	`, envID).Scan(&stateStr, &cur.Mode, &cur.OwnerType, &cur.OwnerID, &curAcq, &curExp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if protocol.EnvState(stateStr) == protocol.EnvStateDestroyed {
		return nil, fmt.Errorf("%w: environment %s is destroyed", ErrConflict, envID)
	}
	if cur.Mode == "" {
		cur.Mode = LeaseModeNone
	}
	if curAcq.Valid {
		t := curAcq.Time.UTC()
		cur.AcquiredAt = &t
	}
	if curExp.Valid {
		t := curExp.Time.UTC()
		cur.ExpiresAt = &t
	}

	now := time.Now().UTC()
	leaseActive := cur.Mode != LeaseModeNone && (cur.ExpiresAt == nil || now.Before(*cur.ExpiresAt))

	if leaseActive {
		sameOwner := ownerID != "" && cur.OwnerID == ownerID && cur.OwnerType == ownerType
		if !sameOwner && !force {
			switch {
			case cur.Mode == LeaseModeExclusive:
				return nil, &LeaseConflictError{Current: cur}
			case cur.Mode == LeaseModeShared && mode == LeaseModeExclusive:
				return nil, &LeaseConflictError{Current: cur}
			}
		}
	}

	var expiresAt *time.Time
	if ttl > 0 {
		exp := now.Add(ttl)
		expiresAt = &exp
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE environments
		SET lease_mode = ?, lease_owner_type = ?, lease_owner_id = ?,
		    lease_acquired_at = ?, lease_expires_at = ?, last_activity_at = ?, updated_at = ?
		WHERE id = ?
	`, mode, ownerType, ownerID, now, expiresAt, now, now, envID); err != nil {
		return nil, err
	}

	return &LeaseInfo{
		Mode:       mode,
		OwnerType:  ownerType,
		OwnerID:    ownerID,
		AcquiredAt: &now,
		ExpiresAt:  expiresAt,
	}, nil
}

// RenewEnvironmentLease extends lease_expires_at when ownerID matches the current lease.
func (s *Store) RenewEnvironmentLease(ctx context.Context, envID, ownerID string, ttl time.Duration) error {
	now := time.Now().UTC()
	var expiresAt *time.Time
	if ttl > 0 {
		exp := now.Add(ttl)
		expiresAt = &exp
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.db.ExecContext(ctx, `
		UPDATE environments
		SET lease_expires_at = ?, last_activity_at = ?, updated_at = ?
		WHERE id = ? AND lease_owner_id = ? AND lease_mode != 'none'
	`, expiresAt, now, now, envID, ownerID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ReleaseEnvironmentLease clears the active lease (if ownerID is empty or
// matches the current lease holder). When restoreOwnerType is non-empty, the
// environment smoothly reverts to a shared lease (e.g. back to "ssh" after an
// attached autonomous run completes).
func (s *Store) ReleaseEnvironmentLease(ctx context.Context, envID, ownerID, restoreOwnerType, restoreOwnerID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UTC()
	nextMode := LeaseModeNone
	var nextAcq any = nil
	if strings.TrimSpace(restoreOwnerType) != "" {
		nextMode = LeaseModeShared
		nextAcq = now
	}

	query := `
		UPDATE environments
		SET lease_mode = ?, lease_owner_type = ?, lease_owner_id = ?,
		    lease_acquired_at = ?, lease_expires_at = NULL, updated_at = ?
		WHERE id = ?
	`
	args := []any{nextMode, strings.TrimSpace(restoreOwnerType), strings.TrimSpace(restoreOwnerID), nextAcq, now, envID}
	if strings.TrimSpace(ownerID) != "" {
		query += ` AND lease_owner_id = ?`
		args = append(args, strings.TrimSpace(ownerID))
	}

	_, err := s.db.ExecContext(ctx, query, args...)
	return err
}

// ReapExpiredLeases resets any lease whose lease_expires_at <= now.
func (s *Store) ReapExpiredLeases(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	var reaped int64
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, lease_expires_at
			FROM environments
			WHERE lease_mode != 'none' AND lease_expires_at IS NOT NULL
		`)
		if err != nil {
			return err
		}
		var expiredIDs []string
		for rows.Next() {
			var id string
			var rawExp any
			if err := rows.Scan(&id, &rawExp); err != nil {
				_ = rows.Close()
				return err
			}
			exp := ParseSQLiteTime(rawExp, time.Time{})
			if !exp.IsZero() && !now.Before(exp.UTC()) {
				expiredIDs = append(expiredIDs, id)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, id := range expiredIDs {
			res, err := tx.ExecContext(ctx, `
				UPDATE environments
				SET lease_mode = 'none', lease_owner_type = '', lease_owner_id = '',
				    lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = ?
				WHERE id = ?
			`, now, id)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			reaped += n
		}
		return nil
	})
	return reaped, err
}

// ListIdleEnvironmentsForHibernation returns non-persistent running environments
// without an active exclusive lease whose latest activity exceeds idle_timeout_sec.
func (s *Store) ListIdleEnvironmentsForHibernation(ctx context.Context, now time.Time) ([]Environment, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT `+envSelectCols+`,
			COALESCE(
				(SELECT ev.created_at FROM environment_events ev WHERE ev.environment_id = environments.id ORDER BY ev.seq DESC LIMIT 1),
				environments.last_activity_at,
				environments.created_at
			) AS latest_event_at
		FROM environments
		WHERE persistent = 0
		  AND state = 'running'
		  AND idle_timeout_sec > 0
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Environment
	for rows.Next() {
		var e Environment
		var projID, nodeID, snapID sql.NullString
		var driverStateStr, reposStr, stateStr string
		var persistentInt, publicPreviewsInt, sshEnabledInt int
		var leaseAcq, leaseExp, lastAct, startedAt, hibAt, destAt sql.NullTime
		var latestEventRaw any

		if err := rows.Scan(
			&e.ID, &projID, &nodeID, &snapID, &e.ExternalID, &e.Name, &e.Slug,
			&e.Provider, &e.RuntimeType, &e.VCPU, &e.MemoryMB, &e.DiskGB, &e.VMInstanceName,
			&driverStateStr, &reposStr, &e.BlueprintYAML, &stateStr, &e.ErrorMessage,
			&persistentInt, &e.IdleTimeoutSec, &publicPreviewsInt,
			&sshEnabledInt, &e.SSHUser, &e.SSHPort, &e.SSHPubKeyFingerprint, &e.SSHHostPublicKey,
			&e.Lease.OwnerType, &e.Lease.OwnerID, &e.Lease.Mode, &leaseAcq, &leaseExp,
			&lastAct, &startedAt, &hibAt, &destAt, &e.CreatedAt, &e.UpdatedAt,
			&latestEventRaw,
		); err != nil {
			return nil, err
		}

		e.ProjectID = projID.String
		e.NodeID = nodeID.String
		e.SnapshotID = snapID.String
		e.State = protocol.EnvState(stateStr)
		e.Persistent = persistentInt != 0
		e.PublicPreviews = publicPreviewsInt != 0
		e.SSHEnabled = sshEnabledInt != 0
		if strings.TrimSpace(driverStateStr) != "" && driverStateStr != "{}" {
			_ = json.Unmarshal([]byte(driverStateStr), &e.DriverState)
		}
		if strings.TrimSpace(reposStr) != "" {
			_ = json.Unmarshal([]byte(reposStr), &e.Repos)
		}
		if e.Repos == nil {
			e.Repos = []EnvironmentRepo{}
		}
		if leaseAcq.Valid {
			t := leaseAcq.Time
			e.Lease.AcquiredAt = &t
		}
		if leaseExp.Valid {
			t := leaseExp.Time
			e.Lease.ExpiresAt = &t
		}
		if lastAct.Valid {
			t := lastAct.Time
			e.LastActivityAt = &t
		}
		if startedAt.Valid {
			t := startedAt.Time
			e.StartedAt = &t
		}
		if hibAt.Valid {
			t := hibAt.Time
			e.HibernatedAt = &t
		}
		if destAt.Valid {
			t := destAt.Time
			e.DestroyedAt = &t
		}

		// Skip environments holding a non-expired exclusive lease.
		if e.Lease.Mode == LeaseModeExclusive && (e.Lease.ExpiresAt == nil || now.Before(e.Lease.ExpiresAt.UTC())) {
			continue
		}

		mostRecent := e.CreatedAt.UTC()
		if e.StartedAt != nil && e.StartedAt.UTC().After(mostRecent) {
			mostRecent = e.StartedAt.UTC()
		}
		if e.LastActivityAt != nil && e.LastActivityAt.UTC().After(mostRecent) {
			mostRecent = e.LastActivityAt.UTC()
		}
		if parsed := ParseSQLiteTime(latestEventRaw, mostRecent).UTC(); parsed.After(mostRecent) {
			mostRecent = parsed
		}
		if now.Sub(mostRecent) >= time.Duration(e.IdleTimeoutSec)*time.Second {
			out = append(out, e)
		}
	}
	if out == nil {
		out = []Environment{}
	}
	return out, rows.Err()
}

func (s *Store) CountActiveEnvironmentsByNode(ctx context.Context, nodeID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM environments
		WHERE node_id = ?
		  AND state IN ('creating', 'running', 'hibernating', 'resuming')
	`, nodeID).Scan(&count)
	return count, err
}

func (s *Store) CountActiveEnvironmentsByProject(ctx context.Context, projectID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1)
		FROM environments
		WHERE project_id = ?
		  AND state != 'destroyed'
	`, projectID).Scan(&count)
	return count, err
}

// --- Environment Previews ---

func (s *Store) UpsertEnvironmentPreview(ctx context.Context, p EnvironmentPreview) (*EnvironmentPreview, error) {
	if strings.TrimSpace(p.Protocol) == "" {
		p.Protocol = "http"
	}
	p.Path = fmt.Sprintf("/preview/%s/%d/", p.EnvironmentID, p.VMPort)
	p.Active = true
	now := time.Now().UTC()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO environment_previews (id, environment_id, name, vm_port, protocol, ready_url, healthy, active, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)
		ON CONFLICT(environment_id, vm_port) DO UPDATE SET
			name = excluded.name,
			protocol = excluded.protocol,
			ready_url = CASE WHEN excluded.ready_url != '' THEN excluded.ready_url ELSE environment_previews.ready_url END,
			healthy = excluded.healthy,
			active = 1
	`, p.ID, p.EnvironmentID, p.Name, p.VMPort, p.Protocol, p.ReadyURL, boolToInt(p.Healthy), now)
	if err != nil {
		return nil, err
	}

	var stored EnvironmentPreview
	var healthyInt, activeInt int
	err = s.db.QueryRowContext(ctx, `
		SELECT id, environment_id, name, vm_port, protocol, ready_url, healthy, active, created_at
		FROM environment_previews
		WHERE environment_id = ? AND vm_port = ?
	`, p.EnvironmentID, p.VMPort).Scan(
		&stored.ID, &stored.EnvironmentID, &stored.Name, &stored.VMPort,
		&stored.Protocol, &stored.ReadyURL, &healthyInt, &activeInt, &stored.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	stored.Healthy = healthyInt != 0
	stored.Active = activeInt != 0
	stored.Path = fmt.Sprintf("/preview/%s/%d/", stored.EnvironmentID, stored.VMPort)
	return &stored, nil
}

func (s *Store) GetEnvironmentPreview(ctx context.Context, id string) (*EnvironmentPreview, error) {
	var p EnvironmentPreview
	var healthyInt, activeInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT id, environment_id, name, vm_port, protocol, ready_url, healthy, active, created_at
		FROM environment_previews
		WHERE id = ?
	`, id).Scan(
		&p.ID, &p.EnvironmentID, &p.Name, &p.VMPort,
		&p.Protocol, &p.ReadyURL, &healthyInt, &activeInt, &p.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.Healthy = healthyInt != 0
	p.Active = activeInt != 0
	p.Path = fmt.Sprintf("/preview/%s/%d/", p.EnvironmentID, p.VMPort)
	return &p, nil
}

func (s *Store) ListEnvironmentPreviews(ctx context.Context, environmentID string) ([]EnvironmentPreview, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, environment_id, name, vm_port, protocol, ready_url, healthy, active, created_at
		FROM environment_previews
		WHERE environment_id = ?
		ORDER BY vm_port ASC
	`, environmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []EnvironmentPreview
	for rows.Next() {
		var p EnvironmentPreview
		var healthyInt, activeInt int
		if err := rows.Scan(
			&p.ID, &p.EnvironmentID, &p.Name, &p.VMPort,
			&p.Protocol, &p.ReadyURL, &healthyInt, &activeInt, &p.CreatedAt,
		); err != nil {
			return nil, err
		}
		p.Healthy = healthyInt != 0
		p.Active = activeInt != 0
		p.Path = fmt.Sprintf("/preview/%s/%d/", p.EnvironmentID, p.VMPort)
		out = append(out, p)
	}
	if out == nil {
		out = []EnvironmentPreview{}
	}
	return out, rows.Err()
}

func (s *Store) DeleteEnvironmentPreview(ctx context.Context, environmentID, previewID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM environment_previews WHERE id = ? AND environment_id = ?`, previewID, environmentID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Environment Events (L1 Provisioning / Service / Preview / Lease Logs) ---

func (s *Store) AppendEnvironmentEvent(
	ctx context.Context,
	environmentID string,
	evType protocol.EnvEventType,
	payload json.RawMessage,
) (*EnvironmentEvent, error) {
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}

	var out *EnvironmentEvent
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var maxSeq int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM environment_events WHERE environment_id = ?`, environmentID).Scan(&maxSeq); err != nil {
			return err
		}
		nextSeq := maxSeq + 1
		now := time.Now().UTC()
		res, err := tx.ExecContext(ctx, `
			INSERT INTO environment_events (environment_id, seq, type, payload_json, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, environmentID, nextSeq, string(evType), string(payload), now)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		out = &EnvironmentEvent{
			ID:            id,
			EnvironmentID: environmentID,
			Seq:           nextSeq,
			Type:          evType,
			Payload:       payload,
			CreatedAt:     now,
		}
		return nil
	})
	return out, err
}

func (s *Store) ListEnvironmentEvents(ctx context.Context, environmentID string, afterSeq int64) ([]EnvironmentEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, environment_id, seq, type, payload_json, created_at
		FROM environment_events
		WHERE environment_id = ? AND seq > ?
		ORDER BY seq ASC
	`, environmentID, afterSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []EnvironmentEvent
	for rows.Next() {
		var ev EnvironmentEvent
		var typeStr, payloadStr string
		if err := rows.Scan(&ev.ID, &ev.EnvironmentID, &ev.Seq, &typeStr, &payloadStr, &ev.CreatedAt); err != nil {
			return nil, err
		}
		ev.Type = protocol.EnvEventType(typeStr)
		ev.Payload = json.RawMessage(payloadStr)
		out = append(out, ev)
	}
	if out == nil {
		out = []EnvironmentEvent{}
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
