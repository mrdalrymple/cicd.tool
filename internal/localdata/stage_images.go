package localdata

import (
	"context"
	"fmt"
	"time"
)

// StageImage is an image reference this workspace's builds have used, and when
// one last did. Docker does not record when an image was last used.
type StageImage struct {
	Reference string
	// Platform chooses the Docker engine that holds the image.
	Platform string
	LastUsed time.Time
}

// RecordImageUse notes that a build used an image. An earlier time than the
// recorded one changes nothing.
func (s *Store) RecordImageUse(ctx context.Context, reference, platform string, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO stage_images (reference, platform, last_used_at) VALUES (?,?,?)
		ON CONFLICT(reference) DO UPDATE SET platform=excluded.platform,
			last_used_at=CASE WHEN excluded.last_used_at > stage_images.last_used_at
				THEN excluded.last_used_at ELSE stage_images.last_used_at END`,
		reference, platform, storedTime(at)); err != nil {
		return fmt.Errorf("record use of image %s: %w", reference, err)
	}
	return nil
}

// StageImagesUnusedSince lists the images no build has used since cutoff.
func (s *Store) StageImagesUnusedSince(ctx context.Context, cutoff time.Time) ([]StageImage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT reference, platform, last_used_at FROM stage_images
		WHERE last_used_at < ? ORDER BY reference`, storedTime(cutoff))
	if err != nil {
		return nil, fmt.Errorf("list unused stage images: %w", err)
	}
	defer rows.Close()
	var images []StageImage
	for rows.Next() {
		var image StageImage
		if err := rows.Scan(&image.Reference, &image.Platform, readTime(&image.LastUsed)); err != nil {
			return nil, fmt.Errorf("read unused stage image: %w", err)
		}
		images = append(images, image)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list unused stage images: %w", err)
	}
	return images, nil
}

// ForgetStageImage deletes an image's record if no build has used the image
// since cutoff, and reports whether it did. Cleanup calls it before removing
// the image, so an image a build has just picked up is left alone.
func (s *Store) ForgetStageImage(ctx context.Context, reference string, cutoff time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM stage_images WHERE reference=? AND last_used_at < ?`, reference, storedTime(cutoff))
	if err != nil {
		return false, fmt.Errorf("forget stage image %s: %w", reference, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("forget stage image %s: %w", reference, err)
	}
	return n > 0, nil
}
