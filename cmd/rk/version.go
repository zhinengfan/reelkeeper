package main

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
)

var (
	buildVersion string
	buildCommit  string
)

type versionInfo struct {
	Version  string `json:"version"`
	Commit   string `json:"commit"`
	Dirty    *bool  `json:"dirty"`
	Platform string `json:"platform"`
}

func currentVersion() versionInfo {
	v := versionInfo{Version: "dev", Commit: "unknown", Platform: runtime.GOOS + "/" + runtime.GOARCH}
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Version != "" && info.Main.Version != "(devel)" {
			v.Version = info.Main.Version
		}
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				v.Commit = setting.Value
			case "vcs.modified":
				if setting.Value == "true" || setting.Value == "false" {
					dirty := setting.Value == "true"
					v.Dirty = &dirty
				}
			}
		}
	}
	if buildVersion != "" {
		v.Version = buildVersion
	}
	if buildCommit != "" {
		v.Commit = buildCommit
	}
	return v
}

func printVersion(w io.Writer, asJSON bool) error {
	v := currentVersion()
	if asJSON {
		return json.NewEncoder(w).Encode(v)
	}
	dirty := "unknown"
	if v.Dirty != nil {
		dirty = fmt.Sprint(*v.Dirty)
	}
	_, err := fmt.Fprintf(w, "rk %s commit=%s dirty=%s platform=%s\n", v.Version, v.Commit, dirty, v.Platform)
	return err
}
