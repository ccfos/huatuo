// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package grafana

import (
	"fmt"
	"net/url"
	"strings"
)

func ParseDashboardBaseURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	base, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse Grafana dashboard base URL: %w", err)
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("Grafana dashboard base URL requires an HTTP or HTTPS host")
	}
	if base.User != nil {
		return nil, fmt.Errorf("Grafana dashboard base URL must not include credentials")
	}
	if strings.ContainsAny(raw, "?#") {
		return nil, fmt.Errorf("Grafana dashboard base URL must not include a query or fragment")
	}
	if base.Path == "" || base.Path == "/" {
		base = base.JoinPath("d")
	}
	return base, nil
}

func DashboardURL(base *url.URL, uid string, params url.Values) string {
	view := base.JoinPath(uid)
	view.RawQuery = params.Encode()
	return view.String()
}
