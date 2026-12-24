package archive

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

var bridgeUUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

// Delivery contains only the bridge fields needed to locate durable output.
// Signed URLs are parsed in memory, never fetched directly or written to a ZIP.
type Delivery struct {
	Day     string   `json:"-"`
	Created int64    `json:"created_at"`
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Status  string   `json:"status"`
	Storage string   `json:"storage"`
	Count   *int     `json:"video_count"`
	URL     string   `json:"video_url"`
	URLs    []string `json:"video_urls"`
}

// DeliveryForTask follows the bridge's UTC admission day. A gateway can record
// the same request on the following day, even before rendering starts.
func (s *Store) DeliveryForTask(task *model.Task) (Delivery, error) {
	var d Delivery
	ts := task.SubmitTime
	if ts <= 0 {
		ts = task.CreatedAt
	}
	if task.Platform == "dreamina-cli" && len(task.Data) > 0 {
		if common.Unmarshal(task.Data, &d) != nil {
			return Delivery{}, errManifest
		}
		if len(d.URLs) == 0 && d.URL != "" {
			d.URLs = []string{d.URL}
		} else if d.URL != "" && d.URL != d.URLs[0] {
			// Two signatures may have different expiry times for the same key.
			primary, err := s.bridgeKey(d.URL)
			if err != nil {
				return Delivery{}, err
			}
			first, err := s.bridgeKey(d.URLs[0])
			if err != nil || first != primary {
				return Delivery{}, errManifest
			}
		}
		if d.Created > 0 {
			ts = d.Created
		} else if len(d.URLs) > 0 {
			key, err := s.bridgeKey(d.URLs[0])
			if err != nil {
				return Delivery{}, err
			}
			rest := strings.TrimPrefix(key, s.Prefix+"/")
			if len(rest) < 11 || rest[10] != '/' {
				return Delivery{}, errManifest
			}
			d.Day = rest[:10]
		}
	}
	if d.Day == "" {
		if ts <= 0 {
			return Delivery{}, errManifest
		}
		d.Day = time.Unix(ts, 0).UTC().Format(dayLayout)
	}
	if _, err := s.Root(d.Day, task.TaskID); err != nil {
		return Delivery{}, err
	}
	return d, nil
}

func (s *Store) bridgeKey(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != s.Name+".oss-"+s.Region+".aliyuncs.com" || u.User != nil || u.RawPath != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/"+s.Prefix+"/") {
		return "", errors.New("untrusted bridge object location")
	}
	return strings.TrimPrefix(u.Path, "/"), nil
}

var ErrIncompleteVideos = errors.New("incomplete bridge delivery")

// BridgeVideos reads existing OSS outputs only. A missing, invalid or
// inaccessible bridge object never authorizes a PUT to its original path.
func (s *Store) BridgeVideos(ctx context.Context, task *model.Task, d Delivery, historical bool) ([]Object, error) {
	if task.Platform != "dreamina-cli" || (d.Storage != "oss" && len(d.URLs) == 0) {
		if historical {
			return nil, errManifest
		}
		return nil, nil
	}
	if historical && (d.Storage != "oss" || d.Status != "completed" || d.Object != "video" || !strings.HasPrefix(task.TaskID, "task_")) {
		return nil, errManifest
	}
	if d.Object != "" && d.Object != "video" || d.ID != "" && task.PrivateData.UpstreamTaskID != "" && d.ID != task.PrivateData.UpstreamTaskID {
		return nil, errManifest
	}
	count := len(d.URLs)
	if d.Count != nil {
		count = *d.Count
		if len(d.URLs) > 0 && len(d.URLs) != count {
			return nil, ErrIncompleteVideos
		}
	}
	if count < 1 || count > 64 || (len(d.URLs) == 0 && d.Created <= 0) {
		return nil, ErrIncompleteVideos
	}
	root, err := s.Root(d.Day, task.TaskID)
	if err != nil {
		return nil, err
	}
	// Older bridges without a gateway ID used the confirmed upstream UUID.
	// Never accept another public task's path as an alias.
	if historical && len(d.URLs) > 0 && bridgeUUID.MatchString(d.ID) && d.ID == task.PrivateData.UpstreamTaskID {
		first, err := s.bridgeKey(d.URLs[0])
		if err != nil {
			return nil, err
		}
		legacy, _ := s.Root(d.Day, d.ID)
		if strings.HasPrefix(first, legacy) {
			root = legacy
		}
	}
	videos := make([]Object, count)
	for i := range count {
		key := fmt.Sprintf("%soutputs/%03d.mp4", root, i+1)
		if len(d.URLs) > 0 {
			got, err := s.bridgeKey(d.URLs[i])
			if err != nil || got != key {
				return nil, errManifest
			}
		}
		obj, err := s.Inspect(ctx, key)
		if err != nil {
			return nil, err
		}
		if mediaExtension(obj.MIME) != ".mp4" {
			return nil, errManifest
		}
		videos[i] = obj
	}
	return videos, nil
}
