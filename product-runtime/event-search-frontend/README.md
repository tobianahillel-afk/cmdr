# Event Search frontend runtime

This directory contains the first-party browser runtime of `CAP-INV-002 / INV-EVS-001` and the Event Inspection / Pivot / Actions frontend surface (`CAP-INV-004`).

Current state: **first-party Web Platform ES modules implementing deep-link state validation, 7 canonical CMDR UI states (+ coexisting `partial+stale`), bounded incremental `role="grid"` result rendering with keyboard navigation, same-origin Event Search & Event Inspection HTTP transports, and `INV-S12` field-copy / Case-link / Artifact-proposal / Evidence-candidate draft actions with fail-closed `INV-S07` re-authorization**.

The accepted engineering architecture is `ENG-DEC-0001`: first-party Web Platform ES modules, native semantic HTML by default, bounded incremental DOM updates, URL/History deep-link state, and zero third-party UI runtime dependencies.

Accessibility note (`R-14`): first-party DOM output includes semantic landmarks, ARIA live regions (`role="status"` / `role="alert"` / `aria-busy`), keyboard grid row navigation (`ArrowUp`/`ArrowDown`/`Home`/`End`/`Enter`/`Space`), and Escape dismissal ordering, verified by automated DOM tests. Full external WCAG 2.2 AA visual/contrast/screen-reader certification is NOT claimed until external browser/AT audits are performed.

Explicitly unresolved/out of scope here:
- autonomous Case-link / Artifact / Evidence mutation while `OPEN-013` and `OPEN-014` remain open (only governed reference-only Class-2 drafts are prepared);
- final query dialect;
- search index or storage engine;
- search provider;
- production Search SLO.
