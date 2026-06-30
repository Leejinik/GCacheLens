package main

import _ "embed"

// manualMD is the usage manual, embedded so the shipped .exe can show it in-app
// without needing the source file on disk.
//
//go:embed 매뉴얼.md
var manualMD string

// GetManual returns the embedded usage manual (markdown).
func (a *App) GetManual() string { return manualMD }
