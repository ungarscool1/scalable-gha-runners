package main

import (
	"slices"
	"strings"
)

// A profile is one runs-on label and the runner image it selects.
type profile struct {
	Name   string   `json:"-"`
	Labels []string `json:"labels"`
	Image  string   `json:"image"`
}

// matchProfile returns the profile whose name is one of the requested labels.
func (a *app) matchProfile(r route, requested []string) (profile, bool) {
	var selected profile
	matches := 0
	for _, name := range r.Profiles {
		p, ok := a.Profiles[name]
		if !ok || len(requested) == 0 {
			continue
		}
		// The profile name is an explicit runs-on label, preventing a generic
		// self-hosted or hosted label from starting an instance.
		foundName := false
		allMatch := true
		for _, label := range requested {
			label = strings.ToLower(label)
			foundName = foundName || label == name
			allMatch = allMatch && slices.Contains(p.Labels, label)
		}
		if foundName && allMatch {
			selected = p
			selected.Name = name
			matches++
		}
	}
	if matches == 0 {
		return a.defaultProfile(r, requested)
	}
	return selected, matches == 1
}

// defaultProfile lets a route opt in to serving jobs that do not name a
// profile, such as a bare `runs-on: self-hosted`. Every requested label must
// still be one of the profile's labels.
func (a *app) defaultProfile(r route, requested []string) (profile, bool) {
	p, ok := a.Profiles[r.DefaultProfile]
	if r.DefaultProfile == "" || !ok || !slices.Contains(r.Profiles, r.DefaultProfile) || len(requested) == 0 {
		return profile{}, false
	}
	for _, label := range requested {
		if !slices.Contains(p.Labels, strings.ToLower(label)) {
			return profile{}, false
		}
	}
	p.Name = r.DefaultProfile
	return p, true
}
