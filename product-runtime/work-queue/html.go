package workqueue

import (
	"bytes"
	"errors"
	"html/template"
	"net/url"
)

// The browser is a second representation of the SAME server-authorized
// projection, not a second route, Saved View engine or trusted client.
var queuePage = template.Must(template.New("command-work-queue").Funcs(template.FuncMap{
	"caseTimelineHref": func(caseID, originIncident, returnQuery string) string {
		return "/case-timeline?case_id=" + url.QueryEscape(caseID) + "&origin_incident=" + url.QueryEscape(originIncident) + returnQuery
	},
}).Parse(`<!doctype html>
<html lang="fr">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Command — Work Queue</title></head>
<body>
<header role="region" aria-label="Barre de contexte"><h1>Work Queue</h1><p>Tenant : {{.Tenant}} — Environnement : {{.Environment}}</p></header>
<nav aria-label="Vues système">
{{range .Views}}<a href="{{.Href}}"{{if .Selected}} aria-current="page"{{end}}>{{.Label}}</a> {{end}}
</nav>
<main>
<h2>Vue : {{.Current}}</h2>
<form method="get" action="/command/work-queue">
<input type="hidden" name="view" value="{{.Current}}">
<label for="queue-status">État exact (Incident ou Task)</label>
<input id="queue-status" name="status" type="text" maxlength="64" value="{{.StatusFilter}}">
<label for="queue-owner">Responsable exact (facultatif)</label>
<input id="queue-owner" name="owner" type="text" maxlength="128" value="{{.OwnerFilter}}">
<label for="queue-group">Regrouper les éléments autorisés</label>
<select id="queue-group" name="group"><option value=""{{if eq .GroupBy ""}} selected{{end}}>Sans regroupement</option><option value="type"{{if eq .GroupBy "type"}} selected{{end}}>Par type</option><option value="status"{{if eq .GroupBy "status"}} selected{{end}}>Par état</option></select>
<label for="queue-sort">Ordre chronologique</label>
<select id="queue-sort" name="sort"><option value="newest"{{if ne .SortOrder "oldest"}} selected{{end}}>Plus récents</option><option value="oldest"{{if eq .SortOrder "oldest"}} selected{{end}}>Plus anciens</option></select>
<button type="submit">Appliquer / effacer la sélection</button>
</form>
{{if .StatusFilter}}<p>Filtre d’état actif : {{.StatusFilter}}</p>{{end}}
{{if .OwnerFilter}}<p>Filtre de responsable actif : {{.OwnerFilter}}</p>{{end}}
{{if .GroupBy}}<p>Regroupement actif : {{.GroupBy}}. Groupes ordonnés par clé et chronologie conservée dans chaque groupe. Chaque page répète son premier titre de groupe.</p>{{end}}
<p role="status" aria-live="polite">État : {{.State}}</p>
{{if .UIStateBannerHTML}}{{.UIStateBannerHTML}}{{end}}
{{if .Diagnostics}}<ul aria-label="Limites de la projection">{{range .Diagnostics}}<li>{{.}}</li>{{end}}</ul>{{end}}
{{if .ViewFreshness}}<p aria-label="Fraîcheur de la vue autorisée">Fraîcheur de la vue autorisée ({{.ViewFreshness.Total}} éléments) : {{.ViewFreshness.Current}} actuels, {{.ViewFreshness.Aging}} vieillissants, {{.ViewFreshness.Stale}} périmés, {{.ViewFreshness.Partial}} partiels, {{.ViewFreshness.Unavailable}} sources indisponibles, {{.ViewFreshness.Unknown}} inconnus. Décompte du filtre et de la vue autorisés, toutes pages confondues ; aucune fraîcheur déduite sans politique source.</p>{{if gt .ViewFreshness.Stale 0}}<p role="status" aria-live="polite">Alerte fraîcheur (stale) : {{.ViewFreshness.Stale}} élément(s) périmé(s) ; vérifier la fraîcheur source avant toute action.</p>{{end}}{{end}}
{{if .Rows}}
<table><caption>Éléments autorisés — page courante (50 maximum)</caption>
<thead><tr><th scope="col">Type</th><th scope="col">Identifiant</th><th scope="col">Responsable</th><th scope="col">État</th><th scope="col">Mis à jour (UTC)</th><th scope="col">Fraîcheur source</th><th scope="col">Contexte</th></tr></thead>
<tbody>{{range .LinkedRows}}{{if .GroupStart}}<tr><th colspan="7" scope="colgroup">{{.GroupLabel}}</th></tr>{{end}}<tr{{if .IsSelected}} aria-selected="true"{{end}}><td>{{.Kind}}</td><th scope="row">{{.ID}}</th><td>{{.Owner}}</td><td>{{.Status}}</td><td>{{.UpdatedAt}}</td><td>{{if .Freshness}}{{.Freshness.State}} — {{.Freshness.Source}}{{if .Freshness.ObservedAt}} · {{.Freshness.ObservedAt}}{{end}}{{if .Freshness.PolicyVersion}} · policy {{.Freshness.PolicyVersion}}{{end}}{{else}}unknown — source non fournie{{end}}</td><td><form method="get" action="/command/work-queue">
<input type="hidden" name="view" value="{{$.Current}}">
{{if $.StatusFilter}}<input type="hidden" name="status" value="{{$.StatusFilter}}">{{end}}
{{if $.OwnerFilter}}<input type="hidden" name="owner" value="{{$.OwnerFilter}}">{{end}}
{{if $.GroupBy}}<input type="hidden" name="group" value="{{$.GroupBy}}">{{end}}
{{if $.SortOrder}}<input type="hidden" name="sort" value="{{$.SortOrder}}">{{end}}
{{if $.CurrentCursor}}<input type="hidden" name="cursor" value="{{$.CurrentCursor}}">{{end}}
<button type="submit" name="selected" value="{{.SelectionToken}}">Sélectionner</button>
</form></td></tr>{{end}}</tbody>
</table>
{{else}}<p>Aucun élément autorisé dans cette vue.</p>{{end}}
<nav aria-label="Pagination de la Work Queue">
{{if .HasPrevious}}<a href="{{.PreviousPageHref}}">Page précédente</a> <a href="{{.FirstPageHref}}">Première page</a>{{end}}
{{if .NextCursor}}<a href="{{.NextPageHref}}">Page suivante</a>{{end}}
</nav>
{{if .Selected}}<section id="selected-context" tabindex="-1" aria-label="Contexte sélectionné"><h3>Élément sélectionné</h3><p>{{.Selected.Kind}} — {{.Selected.ID}}</p><p>Responsable : {{.Selected.Owner}} · État : {{.Selected.Status}} · Mis à jour : {{.Selected.UpdatedAt}}</p><p>Fraîcheur de la source : {{if .Selected.Freshness}}{{.Selected.Freshness.State}} — {{.Selected.Freshness.Source}}{{if .Selected.Freshness.ObservedAt}} · {{.Selected.Freshness.ObservedAt}}{{end}}{{if .Selected.Freshness.PolicyVersion}} · policy {{.Selected.Freshness.PolicyVersion}}{{end}}{{else}}unknown — source non fournie{{end}}</p><h4>Dimensions de coordination (lecture seule)</h4><dl>
{{range .FactorLines}}<dt>{{.Name}}</dt><dd>{{.Value}}{{if .Source}} — {{.Source}}{{end}}{{if .ObservedAt}} · {{.ObservedAt}}{{end}}</dd>{{end}}
</dl><p>Valeur inconnue : source absente ou non autorisée ; aucune priorité n’est calculée automatiquement. L’Inspector complet reste une capacité distincte.</p><h4>Propriété canonique du produit (lecture seule)</h4>
<p aria-label="Propriété canonique autorisée">{{if .SelectedCanonicalOwnership}}{{if .SelectedCanonicalOwnership.ProductOwner}}Produit propriétaire : {{.SelectedCanonicalOwnership.ProductOwner}}{{else}}Produit propriétaire : inconnu{{end}}{{if .SelectedCanonicalOwnership.RegisterSource}} · registre : {{.SelectedCanonicalOwnership.RegisterSource}}{{else}} · registre : non fourni{{end}}{{if .SelectedCanonicalOwnership.RegisterVersion}} · version : {{.SelectedCanonicalOwnership.RegisterVersion}}{{end}}{{if .SelectedCanonicalOwnership.IdentityStatus}} · identité : {{.SelectedCanonicalOwnership.IdentityStatus}}{{else}} · identité : inconnue{{end}}{{else}}Produit propriétaire : inconnu — registre non fourni{{end}}. Le responsable opérationnel ci-dessus est distinct du propriétaire du produit. Aucun transfert ou changement d'affectation n'est effectué.</p>
{{if eq .Selected.Kind "Incident"}}<p><a href="{{.SelectedIncidentDetailHref}}" rel="noreferrer">Ouvrir Incident Detail (lecture seule, autorisation revérifiée)</a></p><h4>Cases Investigate liés (lecture seule)</h4>
{{if .SelectedLinkedCases}}{{if .SelectedLinkedCases.Cases}}
<ul aria-label="Cases Investigate autorisés">{{range .SelectedLinkedCases.Cases}}<li>Case {{.CaseID}} — état {{.Status}} · source de liaison {{.LinkSource}}{{if .LinkVersion}} · version {{.LinkVersion}}{{end}} · fraîcheur du statut {{if .StatusFreshness}}{{.StatusFreshness}}{{else}}unknown{{end}}{{if .StatusSource}} · source du statut {{.StatusSource}}{{else}} · source du statut non fournie{{end}}{{if .StatusObservedAt}} · observé {{.StatusObservedAt}}{{else}} · date inconnue{{end}}{{if .StatusVersion}} · révision {{.StatusVersion}}{{end}} · <a href="{{caseTimelineHref .CaseID $.Selected.ID $.ReturnContextQuery}}" rel="noreferrer">Consulter la chronologie Investigate (autorisation revérifiée à la destination)</a></li>{{end}}</ul>
{{else}}<p>Aucun Case lié visible avec autorisation Investigate actuelle.</p>{{end}}{{else}}<p>Relations inconnues — source Investigate / Object Linking indisponible. Aucun droit Case déduit de l’Incident.</p>{{end}}
{{end}}
<h4>SLA opérationnel (lecture seule)</h4>
<p aria-label="Suivi SLA autorisé">{{if .SelectedSLA}}État : {{.SelectedSLA.State}}{{if .SelectedSLA.PolicySource}} · source : {{.SelectedSLA.PolicySource}}{{end}}{{if .SelectedSLA.PolicyVersion}} · version : {{.SelectedSLA.PolicyVersion}}{{end}}{{if .SelectedSLA.DueAt}} · échéance : {{.SelectedSLA.DueAt}}{{end}}{{if .SelectedSLA.RemainingSeconds}} · restant (secondes) : {{.SelectedSLA.RemainingSeconds}}{{end}}{{if .SelectedSLA.ObservedAt}} · observé : {{.SelectedSLA.ObservedAt}}{{end}}{{if .SelectedSLA.CalendarSource}} · calendrier source : {{.SelectedSLA.CalendarSource}}{{else}} · calendrier : non fourni{{end}}{{if eq .SelectedSLA.State "paused"}} · suspension : {{if .SelectedSLA.PausedAt}}{{.SelectedSLA.PausedAt}}{{else}}horodatage inconnu{{end}} · raison : {{if .SelectedSLA.PauseReason}}{{.SelectedSLA.PauseReason}}{{else}}non fournie{{end}}{{end}}{{else}}unknown — aucun SLA autorisé fourni{{end}}. Aucun seuil ni droit de pause n’est déduit localement.</p></section>{{end}}
</main></body></html>`))

type queuePageView struct {
	Key      View
	Label    string
	Selected bool
	Href     string
}

type queueSelectionRow struct {
	Row
	SelectionToken string
	IsSelected     bool
	GroupStart     bool
	GroupLabel     string
}

type factorLine struct {
	Name       string
	Value      string
	Source     string
	ObservedAt string
}

func selectedFactorLines(f *AuthorizedFactors) []factorLine {
	var d AuthorizedFactors
	if f != nil {
		d = *f
	}
	names := [...]string{"Priorité", "Sévérité", "Urgence", "Impact", "Confiance", "Risque SLA"}
	values := [...]*Dimension{d.Priority, d.Severity, d.Urgency, d.Impact, d.Confidence, d.SLARisk}
	lines := make([]factorLine, 0, len(names))
	for i, dim := range values {
		line := factorLine{Name: names[i], Value: "inconnue"}
		if dim != nil {
			line.Value, line.Source, line.ObservedAt = dim.Value, dim.Source, dim.ObservedAt
		}
		lines = append(lines, line)
	}
	return lines
}

func renderQueuePage(result Result) ([]byte, error) {
	labels := [...]string{"Tout", "Incidents", "Tâches", "Non assignés", "Risque SLA", "Mon travail"}
	views := make([]queuePageView, 0, len(SystemViews))
	for i, key := range SystemViews {
		href := "/command/work-queue?view=" + url.QueryEscape(string(key))
		if result.StatusFilter != "" {
			href += "&status=" + url.QueryEscape(result.StatusFilter)
		}
		if result.SortOrder != "" {
			href += "&sort=" + url.QueryEscape(result.SortOrder)
		}
		if result.OwnerFilter != "" {
			href += "&owner=" + url.QueryEscape(result.OwnerFilter)
		}
		if result.GroupBy != "" {
			href += "&group=" + url.QueryEscape(result.GroupBy)
		}
		views = append(views, queuePageView{Key: key, Label: labels[i], Selected: key == result.View, Href: href})
	}
	selectedToken := ""
	if result.Selected != nil {
		selectedToken = string(result.Selected.Kind) + ":" + result.Selected.ID
	}
	linked := make([]queueSelectionRow, 0, len(result.Rows))
	previousGroup := ""
	for i, row := range result.Rows {
		group := ""
		switch result.GroupBy {
		case "type":
			group = string(row.Kind)
		case "status":
			group = row.Status
		}
		tok := string(row.Kind) + ":" + row.ID
		linked = append(linked, queueSelectionRow{
			Row: row, SelectionToken: tok,
			IsSelected: selectedToken != "" && tok == selectedToken,
			GroupStart: result.GroupBy != "" && (i == 0 || group != previousGroup),
			GroupLabel: group,
		})
		previousGroup = group
	}
	firstPageHref := "/command/work-queue?view=" + url.QueryEscape(string(result.View))
	if result.StatusFilter != "" {
		firstPageHref += "&status=" + url.QueryEscape(result.StatusFilter)
	}
	if result.SortOrder != "" {
		firstPageHref += "&sort=" + url.QueryEscape(result.SortOrder)
	}
	if result.OwnerFilter != "" {
		firstPageHref += "&owner=" + url.QueryEscape(result.OwnerFilter)
	}
	if result.GroupBy != "" {
		firstPageHref += "&group=" + url.QueryEscape(result.GroupBy)
	}
	nextPageHref := ""
	if result.NextCursor != "" {
		nextPageHref = firstPageHref + "&cursor=" + url.QueryEscape(result.NextCursor)
	}
	previousPageHref := firstPageHref
	if result.PreviousCursor != "" {
		previousPageHref = firstPageHref + "&cursor=" + url.QueryEscape(result.PreviousCursor)
	}
	// Propagate strictly presentation-only Work Queue filter/view context into
	// Incident Detail / Case Timeline links when non-default view or filters are active.
	returnContextQuery := ""
	if result.View != Incidents || result.StatusFilter != "" || result.OwnerFilter != "" || result.GroupBy != "" || result.SortOrder != "" {
		rq := url.Values{}
		if result.View != "" {
			rq.Set("return_view", string(result.View))
		}
		if result.StatusFilter != "" {
			rq.Set("return_status", result.StatusFilter)
		}
		if result.OwnerFilter != "" {
			rq.Set("return_owner", result.OwnerFilter)
		}
		if result.GroupBy != "" {
			rq.Set("return_group", result.GroupBy)
		}
		if result.SortOrder != "" {
			rq.Set("return_sort", result.SortOrder)
		}
		if encoded := rq.Encode(); encoded != "" {
			returnContextQuery = "&" + encoded
		}
	}
	selectedIncidentDetailHref := ""
	if result.Selected != nil && result.Selected.Kind == Incident {
		selectedIncidentDetailHref = "/command/incident-detail?incident=" + url.QueryEscape(result.Selected.ID) + returnContextQuery
	}
	// Render canonical §73 UI state banner directly in the live Work Queue HTML page,
	// including coexisting partial+stale when partial projection carries stale sources.
	var uiBannerHTML template.HTML
	isPartial := result.State == "partial"
	isStale := result.ViewFreshness != nil && result.ViewFreshness.Stale > 0
	bannerState := ""
	bannerDetail := ""
	switch {
	case isPartial && isStale:
		bannerState = "partial+stale"
		bannerDetail = "Projection partielle contenant des sources périmées (stale) ; revalider et actualiser avant décision."
	case isPartial:
		bannerState = "partial"
		bannerDetail = "Certaines sources ou métadonnées sont partiellement disponibles."
	case isStale:
		bannerState = "stale"
		bannerDetail = "Des éléments autorisés proviennent de sources périmées (stale) ; actualiser avant décision."
	case result.State == "empty" || len(result.Rows) == 0:
		bannerState = "empty"
		bannerDetail = "Aucun élément autorisé ne correspond à cette vue et à ces filtres."
	}
	if bannerState != "" {
		if renderedBanner, bErr := RenderWorkQueueUIStateBanner(bannerState, bannerDetail); bErr == nil {
			uiBannerHTML = template.HTML(renderedBanner) //nolint:gosec // output of html/template escaping
		}
	}
	var out bytes.Buffer
	err := queuePage.Execute(&out, struct {
		Result
		Current                    View
		Views                      []queuePageView
		LinkedRows                 []queueSelectionRow
		FirstPageHref              string
		PreviousPageHref           string
		NextPageHref               string
		FactorLines                []factorLine
		SelectedIncidentDetailHref string
		ReturnContextQuery         string
		UIStateBannerHTML          template.HTML
	}{Result: result, Current: result.View, Views: views, LinkedRows: linked,
		FirstPageHref: firstPageHref, PreviousPageHref: previousPageHref, NextPageHref: nextPageHref,
		FactorLines:                selectedFactorLines(result.SelectedFactors),
		SelectedIncidentDetailHref: selectedIncidentDetailHref,
		ReturnContextQuery:         returnContextQuery,
		UIStateBannerHTML:          uiBannerHTML})
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// UIStateBanner represents one of the 7 canonical CMDR UI states (§50).
type UIStateBanner struct {
	State  string
	Role   string
	Live   string
	Busy   bool
	Label  string
	Detail string
}

var uiStateBannerTemplate = template.Must(template.New("workqueue-ui-state").Parse(
	`<section role="{{.Role}}" aria-live="{{.Live}}"{{if .Busy}} aria-busy="true"{{end}} data-ui-state="{{.State}}"><h2>{{.Label}}</h2>{{if .Detail}}<p>{{.Detail}}</p>{{end}}</section>`))

// RenderWorkQueueUIStateBanner renders an escaped semantic HTML banner (ARIA status/alert
// live regions and aria-busy) for the 7 canonical CMDR UI states (loading, empty, partial,
// stale, error, offline, permission-denied) plus coexisting partial+stale (§73).
// Scoped to first-party server-rendered HTML markup; does not claim external WCAG 2.2 AA certification.
func RenderWorkQueueUIStateBanner(state, detail string) (string, error) {
	var b UIStateBanner
	switch state {
	case "loading":
		b = UIStateBanner{State: state, Role: "status", Live: "polite", Busy: true, Label: "Chargement", Detail: detail}
	case "empty":
		b = UIStateBanner{State: state, Role: "status", Live: "polite", Label: "Aucun résultat", Detail: detail}
	case "partial":
		b = UIStateBanner{State: state, Role: "status", Live: "polite", Label: "Résultats partiels", Detail: detail}
	case "stale":
		b = UIStateBanner{State: state, Role: "status", Live: "polite", Label: "Données périmées (stale)", Detail: detail}
	case "partial+stale", "partial-stale":
		b = UIStateBanner{State: "partial-stale", Role: "status", Live: "polite", Label: "Résultats partiels et périmés (stale)", Detail: detail}
	case "error":
		b = UIStateBanner{State: state, Role: "alert", Live: "assertive", Label: "Erreur", Detail: detail}
	case "offline":
		b = UIStateBanner{State: state, Role: "status", Live: "polite", Label: "Mode hors ligne (lecture seule)", Detail: detail}
	case "permission-denied":
		b = UIStateBanner{State: state, Role: "alert", Live: "assertive", Label: "Accès refusé", Detail: detail}
	default:
		return "", errors.New("unsupported work-queue ui state")
	}
	var out bytes.Buffer
	if err := uiStateBannerTemplate.Execute(&out, b); err != nil {
		return "", err
	}
	return out.String(), nil
}
