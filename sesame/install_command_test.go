package main

// Die Art "command" nimmt den ersten Weg, dessen Werkzeug da ist, und sagt
// Klartext, wenn keiner der Wege passt.

import (
	"strings"
	"testing"
)

func TestCatalogInstallCommand(t *testing.T) {
	specs := []catalogTool{{Name: "git", Installable: true, Install: &catalogInstall{
		Kind: "command",
		Methods: []catalogMethod{
			{Name: "winget (PowerShell)", Binary: "garantiertnichtvorhanden", Shell: "powershell", Command: "winget install --id Git.Git"},
			{Name: "sh-Weg", Binary: "sh", Shell: "sh", Command: "echo ok"},
		},
	}}}
	steps, err := catalogInstallSteps(specs, "git", t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || !strings.Contains(steps[0].Title, "sh-Weg") {
		t.Fatalf("erwartete genau den zweiten Weg, bekam: %+v", steps)
	}

	// Kein Weg passt -> die Absage muss die fehlenden Werkzeuge nennen.
	specs[0].Install.Methods = []catalogMethod{
		{Name: "winget (PowerShell)", Binary: "garantiertnichtvorhanden", Command: "x"},
	}
	if _, err := catalogInstallSteps(specs, "git", t.TempDir(), ""); err == nil ||
		!strings.Contains(err.Error(), "winget") {
		t.Fatalf("Absage muss den fehlenden Weg nennen, bekam: %v", err)
	}
}
