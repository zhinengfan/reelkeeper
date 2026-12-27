package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ValidPayloadRef accepts a digest name, or an exact legacy path where the
// reader supports one. A matching filename under another root proves nothing.
func ValidPayloadRef(ref, sum, legacyDir string) bool {
	if !deliveryDigest(sum) || strings.ToLower(sum) != sum {
		return false
	}
	name := sum + ".payload"
	return ref == name || filepath.IsAbs(legacyDir) && ref == filepath.Join(legacyDir, name)
}

type routePayload struct {
	Ref    string `json:"ref"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

func (snap *maintenanceSnapshot) verifyPayloadRefs(ctx context.Context, db *sql.DB, manifest maintenanceManifest, dir string) error {
	legacyDir := ""
	if manifest.Operation != "upgrade" {
		legacyDir = filepath.Join(manifest.OriginalDir, "downloads", "private")
	}
	check := func(ref, sum, legacy string, size int64) error {
		if !ValidPayloadRef(ref, sum, legacy) {
			return errors.New("invalid private payload reference")
		}
		if filepath.IsAbs(ref) {
			snap.absolute = true
		} else {
			snap.relative = true
		}
		if manifest.Files == nil {
			return nil // The initial inspection precedes hashing the copy.
		}
		file := filepath.Join("downloads", "private", sum+".payload")
		if manifest.Files[file] != sum {
			return errors.New("missing or changed private payload")
		}
		if size > 0 {
			info, err := os.Lstat(filepath.Join(dir, file))
			if err != nil || info.Size() != size {
				return errors.New("private payload size mismatch")
			}
		}
		return nil
	}

	query := `SELECT '', '', 1, downloader_kind, coalesce(payload_ref,''), coalesce(payload_sha256,'') FROM download_attempt`
	if snap.registry.Version >= 4 {
		// A manual input exists before the first attempt, and can be shared by several jobs.
		query = `SELECT j.route, j.authorization, a.id IS NOT NULL, coalesce(a.downloader_kind,''),
 coalesce(a.payload_ref,''), coalesce(a.payload_sha256,'')
 FROM download_job j LEFT JOIN download_attempt a ON a.job_id=j.id
 UNION ALL SELECT '', '', 0, '', receipt_ref, receipt_sha256 FROM download_delivery`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw, authorization, kind, ref, sum string
		var attempted bool
		if err := rows.Scan(&raw, &authorization, &attempted, &kind, &ref, &sum); err != nil {
			return err
		}
		if ref != "" || sum != "" {
			legacy := ""
			if kind == "bt" {
				legacy = legacyDir
			}
			if err := check(ref, sum, legacy, 0); err != nil {
				return err
			}
		}
		if raw == "" {
			continue
		}
		var route struct {
			Kinds    []string        `json:"kinds"`
			Torrent  json.RawMessage `json:"torrent"`
			Handoff  json.RawMessage `json:"handoff"`
			ShareRef json.RawMessage `json:"share_ref"`
		}
		if json.Unmarshal([]byte(raw), &route) != nil || len(route.Kinds) == 0 {
			return errors.New("invalid download route")
		}
		if route.Torrent == nil && route.Handoff == nil && route.ShareRef == nil {
			continue
		}
		if authorization != "manual" || len(route.Kinds) != 1 || route.Kinds[0] != "bt" && route.Kinds[0] != "pan" {
			return errors.New("invalid private input route")
		}
		if route.ShareRef != nil {
			var share string
			if route.Kinds[0] != "pan" || route.Handoff != nil || route.Torrent != nil || json.Unmarshal(route.ShareRef, &share) != nil {
				return errors.New("invalid private share route")
			}
			if err := check(share+".payload", share, "", 0); err != nil {
				return err
			}
			continue
		}
		binding, legacy := route.Handoff, ""
		if route.Torrent != nil {
			if route.Handoff != nil || route.Kinds[0] != "bt" {
				return errors.New("invalid private torrent route")
			}
			binding, legacy = route.Torrent, legacyDir
		}
		var input routePayload
		if json.Unmarshal(binding, &input) != nil || input.Bytes <= 0 || attempted && input.SHA256 != sum {
			return errors.New("inconsistent private input binding")
		}
		if err := check(input.Ref, input.SHA256, legacy, input.Bytes); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (m maintenanceManifest) payloadPrefix() string {
	return filepath.Join(m.OriginalDir, "downloads", "private") + string(filepath.Separator)
}

const legacyTorrent = `json_extract(nullif(route,''),'$.torrent.ref') = ?1 || json_extract(nullif(route,''),'$.torrent.sha256') || '.payload'`
const portableTorrent = `json_replace(route,'$.torrent.ref',json_extract(route,'$.torrent.sha256') || '.payload')`

func routeTrigger(ctx context.Context, db queryer) (string, error) {
	var trigger string
	if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='trigger' AND tbl_name='download_job'
 AND name='download_route_immutable' AND instr(?,sql || ';')>0`, downloadV4).Scan(&trigger); err != nil {
		return "", errors.New("download_job history changed: missing or modified route trigger")
	}
	return trigger, nil
}

func (m maintenanceManifest) makePayloadsPortable(ctx context.Context, tx *sql.Tx) error {
	prefix := m.payloadPrefix()
	if _, err := tx.ExecContext(ctx, `UPDATE download_attempt SET payload_ref=payload_sha256||'.payload'
 WHERE payload_ref=?||payload_sha256||'.payload'`, prefix); err != nil {
		return err
	}
	if m.Registry.Version < 4 {
		return nil
	}
	var needed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM download_job WHERE `+legacyTorrent+`)`, prefix).Scan(&needed); err != nil || !needed {
		return err
	}
	// Only the unsealed upgrade copy can enter this transaction. Restore the
	// exact trigger before commit; confirmUpgrade checks every resulting route.
	trigger, err := routeTrigger(ctx, tx)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DROP TRIGGER download_route_immutable"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE download_job SET route=`+portableTorrent+` WHERE `+legacyTorrent, prefix); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, trigger)
	return err
}
