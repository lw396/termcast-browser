package version

import (
	"cmp"
	"fmt"
	"strings"
)

const DefaultVersion = "dev"

var (
	Version = DefaultVersion
	Commit  = ""
	Date    = ""
)

type Info struct {
	Version string
	Commit  string
	Date    string
}

func Current() Info {
	return normalize(Info{
		Version: Version,
		Commit:  Commit,
		Date:    Date,
	})
}

func String() string {
	return Current().String()
}

func (i Info) IsDev() bool {
	return normalize(i).Version == DefaultVersion
}

func (i Info) String() string {
	info := normalize(i)
	if info.Commit != "" && info.Date != "" {
		return fmt.Sprintf("%s (commit %s, built %s)", info.Version, info.Commit, info.Date)
	}
	if info.Commit != "" {
		return fmt.Sprintf("%s (commit %s)", info.Version, info.Commit)
	}
	if info.Date != "" {
		return fmt.Sprintf("%s (built %s)", info.Version, info.Date)
	}
	return info.Version
}

func normalize(i Info) Info {
	return Info{
		Version: cmp.Or(strings.TrimSpace(i.Version), DefaultVersion),
		Commit:  strings.TrimSpace(i.Commit),
		Date:    strings.TrimSpace(i.Date),
	}
}
