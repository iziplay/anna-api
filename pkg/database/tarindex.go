package database

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/iziplay/anna-api/pkg/anna"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type TarIndexRepository struct {
	db *gorm.DB
}

func NewTarIndexRepository(db *gorm.DB) *TarIndexRepository {
	return &TarIndexRepository{db: db}
}

func (r *TarIndexRepository) LookupTarMember(ctx context.Context, btih, tarPath string, candidates, baseNames []string) (*anna.TarIndexMember, error) {
	if len(candidates) == 0 && len(baseNames) == 0 {
		return nil, nil
	}

	var rows []TarIndexMember
	query := r.db.WithContext(ctx).Where("btih = ? AND tar_path = ?", btih, tarPath)
	switch {
	case len(candidates) > 0 && len(baseNames) > 0:
		query = query.Where("(member_path IN ? OR member_base IN ?)", candidates, baseNames)
	case len(candidates) > 0:
		query = query.Where("member_path IN ?", candidates)
	default:
		query = query.Where("member_base IN ?", baseNames)
	}
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}

	for _, candidate := range candidates {
		for i := range rows {
			if rows[i].MemberPath == candidate {
				return tarIndexMemberToAnna(rows[i]), nil
			}
		}
	}
	for _, candidate := range candidates {
		for i := range rows {
			if strings.HasSuffix(rows[i].MemberPath, "/"+candidate) {
				return tarIndexMemberToAnna(rows[i]), nil
			}
		}
	}
	if len(rows) > 0 {
		return tarIndexMemberToAnna(rows[0]), nil
	}
	return nil, nil
}

func (r *TarIndexRepository) GetTarIndex(ctx context.Context, btih, tarPath string) (*anna.TarIndexState, error) {
	var row TarIndex
	err := r.db.WithContext(ctx).Where("btih = ? AND tar_path = ?", btih, tarPath).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &anna.TarIndexState{
		TarSize:    row.TarSize,
		NextOffset: row.NextOffset,
		Complete:   row.Complete,
	}, nil
}

func (r *TarIndexRepository) SaveTarIndex(ctx context.Context, btih, tarPath string, state anna.TarIndexState, members []anna.TarIndexMember) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(members) > 0 {
			seen := make(map[string]struct{}, len(members))
			rows := make([]TarIndexMember, 0, len(members))
			for _, member := range members {
				memberPath := sanitizeString(member.Name)
				if memberPath == "" {
					continue
				}
				if _, ok := seen[memberPath]; ok {
					continue
				}
				seen[memberPath] = struct{}{}
				rows = append(rows, TarIndexMember{
					BTIH:       btih,
					TarPath:    tarPath,
					MemberPath: memberPath,
					MemberBase: path.Base(memberPath),
					Offset:     member.Offset,
					Size:       member.Size,
				})
			}
			if len(rows) > 0 {
				if err := tx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "btih"}, {Name: "tar_path"}, {Name: "member_path"}},
					DoUpdates: clause.AssignmentColumns([]string{"member_base", "offset", "size", "updated_at"}),
				}).CreateInBatches(&rows, 1000).Error; err != nil {
					return fmt.Errorf("failed to upsert tar index members: %w", err)
				}
			}
		}

		row := TarIndex{
			BTIH:       btih,
			TarPath:    tarPath,
			TarSize:    state.TarSize,
			NextOffset: state.NextOffset,
			Complete:   state.Complete,
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "btih"}, {Name: "tar_path"}},
			DoUpdates: clause.AssignmentColumns([]string{"tar_size", "next_offset", "complete", "updated_at"}),
		}).Create(&row).Error; err != nil {
			return fmt.Errorf("failed to upsert tar index: %w", err)
		}
		return nil
	})
}

func tarIndexMemberToAnna(row TarIndexMember) *anna.TarIndexMember {
	return &anna.TarIndexMember{
		Name:   row.MemberPath,
		Offset: row.Offset,
		Size:   row.Size,
	}
}
