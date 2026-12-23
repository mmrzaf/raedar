package docker

import (
	"context"
	"errors"
	"net/http"
)

// DiskUsage is Docker's own disk usage.
type DiskUsage struct {
	// ImagesBytes is the size of all images.
	ImagesBytes int64
	// ImagesReclaimableBytes is the size of images no container uses.
	ImagesReclaimableBytes int64
	// BuildCacheBytes is the size of the build cache.
	BuildCacheBytes int64
	// VolumesBytes is the size of all volumes.
	VolumesBytes int64
	// ContainersBytes is the size of the containers' writable layers.
	ContainersBytes int64
}

// objectUsage is the disk usage of one kind of object, as daemons report it
// since API 1.52.
type objectUsage struct {
	TotalSize   int64 `json:"TotalSize"`
	Reclaimable int64 `json:"Reclaimable"`
}

// DiskUsage reads Docker's disk usage report. API 1.52 introduced a summary
// per kind of object. Newer daemons still send the older lists beside it for
// compatibility and are going to drop them, so both forms are read.
func (c *Client) DiskUsage(ctx context.Context) (DiskUsage, error) {
	var raw struct {
		ImageUsage      *objectUsage `json:"ImageUsage"`
		ContainerUsage  *objectUsage `json:"ContainerUsage"`
		VolumeUsage     *objectUsage `json:"VolumeUsage"`
		BuildCacheUsage *objectUsage `json:"BuildCacheUsage"`
		legacyDiskUsage
	}
	if err := c.decode(ctx, "/system/df", nil, false, &raw); err != nil {
		return DiskUsage{}, err
	}
	if raw.ImageUsage == nil && raw.ContainerUsage == nil && raw.VolumeUsage == nil && raw.BuildCacheUsage == nil {
		return raw.sum(), nil
	}
	var usage DiskUsage
	if raw.ImageUsage != nil {
		usage.ImagesBytes = raw.ImageUsage.TotalSize
		usage.ImagesReclaimableBytes = raw.ImageUsage.Reclaimable
	}
	if raw.ContainerUsage != nil {
		usage.ContainersBytes = raw.ContainerUsage.TotalSize
	}
	if raw.VolumeUsage != nil {
		usage.VolumesBytes = raw.VolumeUsage.TotalSize
	}
	if raw.BuildCacheUsage != nil {
		usage.BuildCacheBytes = raw.BuildCacheUsage.TotalSize
	}
	return usage, nil
}

// legacyDiskUsage is the disk usage report before API 1.52: every object with
// its size.
type legacyDiskUsage struct {
	Images []struct {
		Size       int64 `json:"Size"`
		Containers int64 `json:"Containers"`
	} `json:"Images"`
	BuildCache []struct {
		Size int64 `json:"Size"`
	} `json:"BuildCache"`
	Volumes []struct {
		UsageData struct {
			Size int64 `json:"Size"`
		} `json:"UsageData"`
	} `json:"Volumes"`
	Containers []struct {
		SizeRw int64 `json:"SizeRw"`
	} `json:"Containers"`
}

// sum adds the objects up.
func (l legacyDiskUsage) sum() DiskUsage {
	var usage DiskUsage
	for _, image := range l.Images {
		usage.ImagesBytes += image.Size
		if image.Containers == 0 {
			usage.ImagesReclaimableBytes += image.Size
		}
	}
	for _, cache := range l.BuildCache {
		usage.BuildCacheBytes += cache.Size
	}
	for _, volume := range l.Volumes {
		// The size is -1 for a volume whose driver cannot tell.
		usage.VolumesBytes += max(volume.UsageData.Size, 0)
	}
	for _, container := range l.Containers {
		usage.ContainersBytes += container.SizeRw
	}
	return usage
}

// IsDiskUsageForbidden reports whether err is the well-known case of a
// socket proxy that does not allow GET /system/df. Callers demote the log
// level for this case so the host source does not warn every 15 minutes
// about an intended restriction.
func IsDiskUsageForbidden(err error) bool {
	var status *StatusError
	if !errors.As(err, &status) || status.Path != "/system/df" {
		return false
	}
	switch status.Code {
	case http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
		return true
	}
	return false
}
