package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/AbrahamCete/sigpac-cli/internal/sigpac"
)

// sanitizeText removes ANSI escape sequences (CSI/OSC/ESC), ASCII/C1 control chars,
// Unicode BiDi overrides/isolates/marks, and Unicode line/paragraph separators.
func sanitizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b {
			if i+1 < len(runes) {
				next := runes[i+1]
				if next == '[' {
					i += 2
					for i < len(runes) && (runes[i] < 0x40 || runes[i] > 0x7e) {
						i++
					}
					continue
				}
				if next == ']' {
					i += 2
					for i < len(runes) {
						if runes[i] == 0x07 {
							break
						}
						if runes[i] == 0x1b && i+1 < len(runes) && runes[i+1] == '\\' {
							i++
							break
						}
						i++
					}
					continue
				}
				i++
			}
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
			}
			continue
		}
		if r == 0x061c || r == 0x200e || r == 0x200f ||
			(r >= 0x202a && r <= 0x202e) ||
			(r >= 0x2066 && r <= 0x2069) ||
			r == 0x2028 || r == 0x2029 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func writeJSON(w io.Writer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	_, err := w.Write(escapeJSONDisplayControls(buf.Bytes()))
	return err
}

func fallbackDash(s string) string {
	c := sanitizeText(strings.TrimSpace(s))
	if c == "" {
		return "-"
	}
	return c
}

func formatIntPtr(v *int) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *v)
}

func formatInt64Ptr(v *int64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *v)
}

func formatFloatPtr(v *float64, decimals int, suffix string) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.*f%s", decimals, *v, suffix)
}

func formatCentroid(g *sigpac.GeometrySummary) string {
	if g == nil || g.Centroid == nil {
		return "-"
	}
	return fmt.Sprintf("%.5f,%.5f", g.Centroid[1], g.Centroid[0]) // lat,lon for readability
}

func formatGeomType(g *sigpac.GeometrySummary) string {
	if g == nil || g.Type == "" {
		return "-"
	}
	return sanitizeText(g.Type)
}

func renderCollectionsHuman(w io.Writer, res *sigpac.CollectionsResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "SIGPAC OGC API Collections (%d)\n", res.Count)
	fmt.Fprintf(&buf, "%-26s  %-34s  %s\n", "ID", "TITLE", "CRS")
	for _, c := range res.Collections {
		fmt.Fprintf(&buf, "%-26s  %-34s  %s\n",
			truncate(sanitizeText(c.ID), 26),
			truncate(fallbackDash(c.Title), 34),
			fallbackDash(c.SpatialCRS),
		)
	}
	fmt.Fprintf(&buf, "Attribution: %s\n", sanitizeText(res.Attribution))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderParcelsHuman(w io.Writer, res *sigpac.ParcelSearchResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "SIGPAC Parcels (%s) — returned=%d matched=%s\n",
		sanitizeText(res.Layer), res.Count, formatIntPtr(res.NumberMatched))
	if len(res.Parcels) == 0 {
		fmt.Fprintln(&buf, "No agricultural enclosures found in the requested area.")
	} else {
		fmt.Fprintf(&buf, "%-12s  %-22s  %-8s  %-8s  %-10s  %s\n",
			"DN_PK", "SIGPAC_REF", "SLOPE%", "ALT_M", "GEOM", "CENTROID (lat,lon)")
		for _, p := range res.Parcels {
			fmt.Fprintf(&buf, "%-12s  %-22s  %-8s  %-8s  %-10s  %s\n",
				formatInt64Ptr(p.DNPK),
				truncate(fallbackDash(p.SIGPACRef), 22),
				formatFloatPtr(p.PendienteMedia, 1, ""),
				formatFloatPtr(p.Altitud, 0, ""),
				truncate(formatGeomType(p.Geometry), 10),
				formatCentroid(p.Geometry),
			)
		}
	}
	for _, warn := range res.Warnings {
		fmt.Fprintf(&buf, "Warning: %s\n", sanitizeText(warn))
	}
	fmt.Fprintf(&buf, "Attribution: %s\n", sanitizeText(res.Attribution))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderCropsHuman(w io.Writer, res *sigpac.CropSearchResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "SIGPAC Declared Crops (%s) — returned=%d matched=%s\n",
		sanitizeText(res.Layer), res.Count, formatIntPtr(res.NumberMatched))
	if len(res.Crops) == 0 {
		fmt.Fprintln(&buf, "No declared crops found in the requested area.")
	} else {
		fmt.Fprintf(&buf, "%-12s  %-22s  %-6s  %-5s  %-10s  %-10s  %s\n",
			"DN_PK", "SIGPAC_REF", "PROD", "SIST", "SUPCULT", "EXP_NUM", "CENTROID (lat,lon)")
		for _, c := range res.Crops {
			fmt.Fprintf(&buf, "%-12s  %-22s  %-6s  %-5s  %-10s  %-10s  %s\n",
				formatInt64Ptr(c.DNPK),
				truncate(fallbackDash(c.SIGPACRef), 22),
				formatIntPtr(c.ParcProducto),
				truncate(fallbackDash(c.ParcSistExp), 5),
				formatInt64Ptr(c.ParcSupCult),
				truncate(fallbackDash(c.ExpNum), 10),
				formatCentroid(c.Geometry),
			)
		}
	}
	for _, warn := range res.Warnings {
		fmt.Fprintf(&buf, "Warning: %s\n", sanitizeText(warn))
	}
	fmt.Fprintf(&buf, "Attribution: %s\n", sanitizeText(res.Attribution))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderLandscapeHuman(w io.Writer, res *sigpac.LandscapeSearchResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "SIGPAC Landscape Elements (kind=%s) — returned=%d matched=%s\n",
		sanitizeText(res.Kind), res.Count, formatIntPtr(res.NumberMatched))
	if len(res.Elements) == 0 {
		fmt.Fprintln(&buf, "No landscape elements found in the requested area.")
	} else {
		fmt.Fprintf(&buf, "%-8s  %-10s  %-6s  %-6s  %-6s  %-10s  %s\n",
			"KIND", "DN_PK", "TYPE", "PROV", "MUN", "GEOM", "CENTROID (lat,lon)")
		for _, el := range res.Elements {
			fmt.Fprintf(&buf, "%-8s  %-10s  %-6s  %-6s  %-6s  %-10s  %s\n",
				truncate(sanitizeText(el.Kind), 8),
				formatInt64Ptr(el.DNPK),
				truncate(fallbackDash(el.TipoElemento), 6),
				formatIntPtr(el.Provincia),
				formatIntPtr(el.Municipio),
				truncate(formatGeomType(el.Geometry), 10),
				formatCentroid(el.Geometry),
			)
		}
	}
	for _, warn := range res.Warnings {
		fmt.Fprintf(&buf, "Warning: %s\n", sanitizeText(warn))
	}
	fmt.Fprintf(&buf, "Attribution: %s\n", sanitizeText(res.Attribution))
	_, err := w.Write(buf.Bytes())
	return err
}

func renderCountHuman(w io.Writer, res *sigpac.CountResult) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "SIGPAC Feature Count — layer=%s mode=%s\n",
		sanitizeText(res.Layer), sanitizeText(res.Query.Mode))
	if res.Query.Province != nil {
		fmt.Fprintf(&buf, "Province:       %02d\n", *res.Query.Province)
	}
	if res.Query.BBox != nil {
		fmt.Fprintf(&buf, "BBox (CRS84):   %.6f,%.6f,%.6f,%.6f\n",
			res.Query.BBox[0], res.Query.BBox[1], res.Query.BBox[2], res.Query.BBox[3])
	}
	fmt.Fprintf(&buf, "Number matched: %s\n", formatIntPtr(res.NumberMatched))
	for _, warn := range res.Warnings {
		fmt.Fprintf(&buf, "Warning: %s\n", sanitizeText(warn))
	}
	fmt.Fprintf(&buf, "Attribution:    %s\n", sanitizeText(res.Attribution))
	_, err := w.Write(buf.Bytes())
	return err
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return string(r[:max])
	}
	return string(r[:max-1]) + "…"
}
