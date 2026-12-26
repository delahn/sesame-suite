package main

// constraints.go — Vorlagen-Beschränkungen für POST /jobs (Punkt 4).
//
// Eine Vorlage kann in ihren Tags steuern, wo sie laufen darf:
//
//	only:<rechner>     — nur auf diesem Rechner (mehrfach = ODER-Liste)
//	needs:comfy>=0.49  — verlangt diese ComfyUI-Fassung (>=, >, ==, =)
//
// Alles andere in den Vorlagen-Tags ist ein THEMA und wird hier nicht gelesen.
// Tags am Auftrag sind Zielrechner, Tags an der Vorlage sind Thema — diese
// Doppelbedeutung ist die Falle: Themen-Tags dürfen nie gegen Auftrags-Tags
// gehalten werden, sonst schlägt tags:["bild"] auf die Vorlage "foto" fehl.
// only: ist die Notbremse (Momentaufnahme, veraltet beim Aufrüsten eines
// Rechners), needs: die feine Regel — sie wird geprüft, sobald der Hub die
// ComfyUI-Fassung eines Rechners kennt (Meldung im Beat oder machine-facts.json).

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

// templateConstraints sind die gelesenen Beschränkungen einer Vorlage.
type templateConstraints struct {
	Only  []string          // erlaubte Rechnernamen, kleingeschrieben; leer = alle
	Needs map[string]string // z.B. "comfy" -> ">=0.49"
}

// parseConstraints liest only:/needs: aus Vorlagen-Tags. Der Rest ist Thema.
func parseConstraints(tags []string) templateConstraints {
	c := templateConstraints{Needs: map[string]string{}}
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		switch {
		case strings.HasPrefix(low, "only:"):
			name := strings.TrimSpace(low[len("only:"):])
			if name != "" {
				c.Only = append(c.Only, name)
			}
		case strings.HasPrefix(low, "needs:"):
			spec := strings.TrimSpace(t[len("needs:"):])
			for _, op := range []string{">=", "<=", "==", ">", "<", "="} {
				if i := strings.Index(spec, op); i > 0 {
					what := strings.ToLower(strings.TrimSpace(spec[:i]))
					ver := strings.TrimSpace(spec[i+len(op):])
					if op == "=" {
						op = "=="
					}
					if what != "" && ver != "" {
						c.Needs[what] = op + ver
					}
					break
				}
			}
		}
	}
	return c
}

// empty meldet, ob überhaupt eine Beschränkung vorliegt.
func (c templateConstraints) empty() bool {
	return len(c.Only) == 0 && len(c.Needs) == 0
}

// versionSatisfies prüft eine Bedingung wie ">=0.49" gegen eine Fassung wie
// "0.49.3". Abschnitte werden als Zahlen verglichen (fehlend = 0); was keine
// Zahl ist, vergleichen wir lexikalisch — nie raten, immer vergleichen.
func versionSatisfies(constraint, have string) bool {
	ops := []string{">=", "<=", "==", ">", "<"}
	op, rest := "", constraint
	for _, o := range ops {
		if strings.HasPrefix(constraint, o) {
			op, rest = o, strings.TrimSpace(constraint[len(o):])
			break
		}
	}
	if op == "" {
		op, rest = "==", strings.TrimSpace(constraint)
	}
	cmp := compareVersions(have, rest)
	switch op {
	case ">=":
		return cmp >= 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	case "<":
		return cmp < 0
	default:
		return cmp == 0
	}
}

// compareVersions vergleicht zwei Fassungen abschnittsweise: -1, 0, +1.
func compareVersions(a, b string) int {
	as := strings.FieldsFunc(a, func(r rune) bool { return r == '.' || r == '-' || r == '+' })
	bs := strings.FieldsFunc(b, func(r rune) bool { return r == '.' || r == '-' || r == '+' })
	for i := 0; i < len(as) || i < len(bs); i++ {
		x, y := "", ""
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		xi, xe := strconv.Atoi(x)
		yi, ye := strconv.Atoi(y)
		switch {
		case xe == nil && ye == nil:
			if xi != yi {
				if xi < yi {
					return -1
				}
				return 1
			}
		default:
			if x != y {
				if x < y {
					return -1
				}
				return 1
			}
		}
	}
	return 0
}

// machineInfo ist das, was der Hub über einen Rechner weiß.
type machineInfo struct {
	Name       string
	Tags       []string
	Roles      []string
	ComfyUIVer string // gemeldete ComfyUI-Fassung; "" = unbekannt
}

// checkJobConstraints prüft einen Auftrag gegen die Beschränkungen seiner
// Vorlage. err hält den Auftrag hart ab (Notbremse only:, bekannte Verletzung
// von needs:), warnings melden, was sich nicht prüfen ließ. Gegen Themen-Tags
// wird nichts gehalten — siehe den Kommentar oben.
func checkJobConstraints(cons templateConstraints, j job, machines []machineInfo) (warnings []string, err error) {
	if cons.empty() {
		return nil, nil
	}
	allowed := func(name string) bool {
		if len(cons.Only) == 0 {
			return true
		}
		low := strings.ToLower(strings.TrimSpace(name))
		for _, a := range cons.Only {
			if a == low {
				return true
			}
		}
		return false
	}

	var clashing, unknown []string
	matched := 0
	for _, m := range machines {
		// Nur Rechner, die der Auftrag erreichen würde (Rechnername zählt
		// als eigenes Tag) — wer nicht in Frage käme, verletzt auch nichts.
		if !hasTags(j.Tags, m.Name, m.Tags) || !hasRoles(j.Roles, m.Roles) {
			continue
		}
		matched++
		if !allowed(m.Name) {
			clashing = append(clashing, m.Name)
			continue
		}
		for what, spec := range cons.Needs {
			if what != "comfy" {
				unknown = append(unknown, "needs:"+what+" — nur comfy wird geprüft")
				continue
			}
			if strings.TrimSpace(m.ComfyUIVer) == "" {
				unknown = append(unknown,
					fmt.Sprintf("ComfyUI-Version von %s unbekannt — needs:comfy%s nicht geprüft", m.Name, spec))
				continue
			}
			if !versionSatisfies(spec, m.ComfyUIVer) {
				clashing = append(clashing, fmt.Sprintf("%s (ComfyUI %s)", m.Name, m.ComfyUIVer))
			}
		}
	}

	if len(clashing) > 0 {
		sort.Strings(clashing)
		if len(cons.Only) > 0 {
			return nil, fmt.Errorf(
				"die Vorlage erlaubt nur: %s — der Auftrag würde auch auf %s laufen. "+
					"Ziele ihn mit tags:[\"<rechner>\"] auf einen erlaubten Rechner",
				strings.Join(cons.Only, ", "), strings.Join(clashing, ", "))
		}
		var bed []string
		for what, spec := range cons.Needs {
			bed = append(bed, "needs:"+what+spec)
		}
		sort.Strings(bed)
		return nil, fmt.Errorf(
			"die Vorlage verlangt %s — der Auftrag würde auch auf %s laufen",
			strings.Join(bed, ", "), strings.Join(clashing, ", "))
	}
	if matched == 0 {
		unknown = append(unknown,
			"kein bekannter Rechner passt zu Rollen/Tags des Auftrags — die Beschränkungen ließen sich nicht prüfen")
	}
	sort.Strings(unknown)
	// Dubletten fallen lassen (zwei erlaubte Rechner, dieselbe Warnung).
	out := unknown[:0]
	for i, w := range unknown {
		if i == 0 || w != unknown[i-1] {
			out = append(out, w)
		}
	}
	return out, nil
}

// checkWorkflowRouting liest die Tags einer Vorlage und prueft den Auftrag.
// Fehlt die Vorlage, gibt es eine Warnung statt eines Fehlers — der Worker
// meldet das ohnehin, und die Zuordnungspruefung darf nichts erfinden.
func checkWorkflowRouting(store *workflowStore, j job, machines []machineInfo) ([]string, error) {
	data, err := store.read(j.Workflow)
	if err != nil {
		return []string{"Vorlage " + j.Workflow + " nicht lesbar — Beschränkungen nicht geprüft"}, nil
	}
	info, err := os.Stat(store.path(j.Workflow))
	if err != nil {
		return []string{"Vorlage " + j.Workflow + " nicht lesbar — Beschränkungen nicht geprüft"}, nil
	}
	meta := store.metaOf(j.Workflow, data, info)
	return checkJobConstraints(parseConstraints(meta.Tags), j, machines)
}

// machineFact ist eine gesetzte Angabe zu einem Rechner aus machine-facts.json.
type machineFact struct {
	ComfyUIVersion string `json:"comfyui_version,omitempty"`
}

// loadMachineFacts liest machine-facts.json neben der Warteschlange, z.B.
// {"pc1": {"comfyui_version": "0.49.3"}}. Fehlt die Datei, bleibt alles
// unbekannt — nie raten.
func loadMachineFacts(path string) map[string]machineFact {
	facts := map[string]machineFact{}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &facts)
	}
	return facts
}

// machineInfos baut die Rechnerliste fuer die Zuordnungspruefung: gemeldete
// Rechner (Beats) mit Tags und Rollen; die ComfyUI-Fassung kommt aus dem Beat
// oder aus machine-facts.json — der Beat gewinnt, er ist die lebende Meldung.
func machineInfos(factsPath string) []machineInfo {
	beatsMu.Lock()
	snap := make(map[string]beat, len(beats))
	for k, v := range beats {
		snap[k] = v
	}
	beatsMu.Unlock()
	facts := loadMachineFacts(factsPath)
	out := make([]machineInfo, 0, len(snap))
	for name, b := range snap {
		mi := machineInfo{Name: name, Tags: b.Tags, Roles: b.Roles, ComfyUIVer: b.ComfyUIVersion}
		if mi.ComfyUIVer == "" {
			mi.ComfyUIVer = facts[name].ComfyUIVersion
		}
		out = append(out, mi)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
