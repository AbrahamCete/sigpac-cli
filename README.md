# sigpac-cli

Standalone, zero-dependency Go CLI and strictly read-only stdio MCP server for Spain's **SIGPAC** (*Sistema de Información Geográfica de Parcelas Agrícolas*) OGC API Features GeoJSON service published by **FEGA / MAPA** (`https://sigpac-hubcloud.es/ogcapi`, **CC-BY 4.0**).

## Features

- **Keyless & read-only**: queries public HTTP `GET` OGC API Features endpoints without API keys, accounts, cookies, browser automation, or background daemons.
- **Five official SIGPAC collections**:
  - `recintos` (~71.14M agricultural enclosures)
  - `cultivo_declarado` (~17.79M declared crops)
  - `elementos_paisaje_area` (~527k polygon landscape elements)
  - `elementos_paisaje_linea` (~3.54M linear landscape elements)
  - `elementos_paisaje_punto` (~13.6k point landscape elements)
- **Built-in spatial & query safety guards**:
  - Validates coordinates against Spain bounds (`lat [26.0, 45.0]`, `lon [-20.0, 6.0]`) with an explicit hint when latitude and longitude appear swapped.
  - Caps point radius (`1..1000 m`, default `100 m`) and CRS84 bounding box span (`<= 0.05° x 0.05°`) so responses remain fast (~0.2s) and bounded.
  - Never constructs compound CQL `provincia AND municipio` queries or unindexed ad-hoc parameters that time out upstream.
- **Compact & honest GeoJSON normalization**:
  - Omits raw polygon coordinate arrays by default, computing `geometry.type`, `geometry.centroid` (`[lon, lat]`, numerically stable local-origin area/length-weighted with polygon interior hole subtraction), `geometry.bbox` (`[minLon, minLat, maxLon, maxLat]`), and `geometry.vertex_count`. Pass `--include-geometry` (JSON-only; cannot be combined with `--human`) / `include_geometry: true` to opt in to raw GeoJSON geometries.
  - Preserves `number_matched`, `number_returned`, open temporal extent endpoints (`null`), and nullable attributes (`pendiente_media`, `altitud`, `parc_producto`, `parc_supcult`, etc.) without fabricating `0`, emits explicit truncation warnings when `number_matched > number_returned` (or `rel=next` is present), and emits explicit sample warnings on `count` responses.
- **JSON-first CLI & hardened MCP server**:
  - Structured JSON output on stdout for all data commands and `version`, terminal-safe sanitized `--human` tables (stripping ANSI/C1/BiDi control characters), plain-text `help`, and stable exit codes (`0`, `1`, `2`, `3`).
  - `sigpac mcp` serves a hardened JSON-RPC 2.0 stdio MCP server exposing 5 read-only tools.

## Installation

Build from source with Go 1.24+ (zero external Go dependencies):

```bash
CGO_ENABLED=0 go build -o sigpac ./cmd/sigpac
```

Or install directly:

```bash
go install github.com/AbrahamCete/sigpac-cli/cmd/sigpac@latest
```

## CLI Usage

```bash
# List available SIGPAC OGC API Features collections
sigpac collections
sigpac collections --human

# Find agricultural enclosures around coordinates (default 100 m radius)
sigpac parcel --lat 37.775 --lon -3.785 --radius-m 200 --limit 5

# Find agricultural enclosures by CRS84 bounding box (minLon,minLat,maxLon,maxLat)
sigpac parcel --bbox -3.79,37.77,-3.78,37.78 --limit 5 --human

# Fetch one agricultural enclosure by exact SIGPAC primary key (dn_pk; JSON-only --include-geometry)
sigpac parcel --dn-pk 233788127 --include-geometry

# Find declared crops within a small bounding box
sigpac crops --bbox -3.79,37.77,-3.78,37.78 --limit 5

# Find landscape elements (kind: area, linea, punto, or all)
sigpac landscape --kind all --lat 37.775 --lon -3.785 --radius-m 300

# Count features in one layer by Spanish INE province (1..52) or small spatial window
sigpac count --layer recintos --province 28
sigpac count --layer cultivo_declarado --bbox -3.79,37.77,-3.78,37.78

# Print CLI version (JSON by default, text with --human)
sigpac version
sigpac version --human
```

### Exit Codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Upstream/network error, HTTP `403`/`429` rate limit, malformed response, or stdout write error |
| `2` | Invalid arguments, flags, coordinates outside Spain, excessive bbox/radius, or invalid `SIGPAC_BASE_URL` |
| `3` | Requested `dn_pk` enclosure or upstream resource not found |

## MCP Server (`sigpac mcp`)

Configure your MCP host to launch the read-only stdio server:

```json
{
  "mcpServers": {
    "sigpac": {
      "command": "sigpac",
      "args": ["mcp"]
    }
  }
}
```

Exposed read-only tools (`readOnlyHint: true`, `destructiveHint: false`, `idempotentHint: true`, `openWorldHint: true`):

- `sigpac_list_collections`
- `sigpac_find_parcels`
- `sigpac_find_crops`
- `sigpac_find_landscape`
- `sigpac_count_features`

## Environment Variables & Network Behavior

- `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`: honored by Go's standard HTTP transport when connecting to `https://sigpac-hubcloud.es`.
- `SIGPAC_BASE_URL`: optional loopback-only override (`localhost`, `127.0.0.1`, `[::1]`) strictly for local testing. Setting it empty or whitespace fails closed with exit code `2` (zero network I/O). Loopback overrides disable proxy routing (`Proxy: nil`) and restrict dialing exclusively to verified loopback addresses.
- `SIGPAC_LIVE=1`: opt-in environment variable to enable live integration tests (`SIGPAC_LIVE=1 go test -v -count=1 -run TestLive ./...`).

## Data Source, License & Known Limitations

- **Source & Attribution**: Fondo Español de Garantía Agraria (**FEGA**) / Ministerio de Agricultura, Pesca y Alimentación (**MAPA**), `https://sigpac-hubcloud.es/ogcapi`.
- **Dataset License**: **CC-BY 4.0** (`https://creativecommons.org/licenses/by/4.0/`), as declared in `/ogcapi/openapi`.
- **Upstream limitations**:
  - The SIGPAC OGC API Features deployment (`v0.21.0`) exposes `recintos` with enclosure hierarchy (`provincia`, `municipio`, `agregado`, `zona`, `poligono`, `parcela`, `recinto`), `pendiente_media`, and `altitud`; optional attributes not present in a response are omitted rather than fabricated.
  - Single-province CQL filtering (`filter=provincia=<1..52>`) responds quickly on `recintos` and the three `elementos_paisaje_*` layers, whereas `cultivo_declarado` may time out upstream on province-wide CQL scans; prefer spatial `--bbox` or `--lat/--lon` queries for `cultivo_declarado`.
  - Cross-scheme, cross-host, cross-port, and route/query-altering redirects are blocked; responses are capped at 16 MiB decompressed; HTTP `403`/`429` and `500`/`502`/`504` fail without retry; transient `503`/network errors retry at most once respecting valid `Retry-After <= 5s`.

## Software License

MIT License — see [LICENSE](LICENSE).
