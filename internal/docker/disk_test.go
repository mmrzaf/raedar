package docker

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsDiskUsageForbidden(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"other 403", &StatusError{Path: "/containers/abc/json", Code: 403}, false},
		{"system/df 403", &StatusError{Path: "/system/df", Code: 403}, true},
		{"system/df 404", &StatusError{Path: "/system/df", Code: 404}, true},
		{"system/df 405", &StatusError{Path: "/system/df", Code: 405}, true},
		{"wrapped", fmt.Errorf("read disk usage: %w", &StatusError{Path: "/system/df", Code: 403}), true},
		{"system/df 500", &StatusError{Path: "/system/df", Code: 500}, false},
		{"unrelated", errors.New("connection refused"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsDiskUsageForbidden(tc.err); got != tc.want {
				t.Fatalf("IsDiskUsageForbidden(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestDiskUsageForms(t *testing.T) {
	summary := `"ImageUsage":{"TotalCount":4,"TotalSize":900,"Reclaimable":300},"ContainerUsage":{"TotalSize":50},
		"VolumeUsage":{"TotalSize":70},"BuildCacheUsage":{"TotalSize":20,"Reclaimable":20}`
	lists := `"Images":[{"Size":600,"Containers":1},{"Size":300,"Containers":0}],"Containers":[{"SizeRw":50}],
		"Volumes":[{"UsageData":{"Size":70}},{"UsageData":{"Size":-1}}],"BuildCache":[{"Size":20}]`
	want := DiskUsage{ImagesBytes: 900, ImagesReclaimableBytes: 300, ContainersBytes: 50, VolumesBytes: 70, BuildCacheBytes: 20}
	for version, body := range map[string]string{
		"1.51": "{" + lists + "}",
		"1.52": "{" + summary + "," + lists + "}",
		"1.60": "{" + summary + "}", // once the lists are gone
	} {
		t.Run(version, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/version":
					fmt.Fprintf(w, `{"ApiVersion":%q}`, version)
				case "/v" + version + "/system/df":
					fmt.Fprint(w, body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client, err := Connect(t.Context(), "tcp://"+strings.TrimPrefix(server.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.DiskUsage(t.Context())
			if err != nil || got != want {
				t.Errorf("DiskUsage() = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}
