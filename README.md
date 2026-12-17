# comparador-energia-cli

A standalone, zero-dependency Go CLI and strictly read-only stdio MCP server for Spain's **CNMC Energy Offers Comparator** (*Comisión Nacional de los Mercados y la Competencia*, `comparador.cnmc.gob.es`).

No account, API key, cookies, or local state files are required. Every command performs read-only HTTP `GET` queries against CNMC's public endpoints and outputs structured JSON by default (with `--human` for terminal-safe human-readable output, plain text for `help`, and JSON-RPC 2.0 over stdio for `mcp`).

## Features

- **Electricity tariff comparison (`electricity`)**: Compares 2.0TD market offers and the regulated PVPC tariff for any Spanish postal code (`01001`–`52999`), contracted power (P1/P2 kW), and annual consumption (total kWh or explicit P1/P2/P3 breakdown), with filters for additional services, permanence commitments, and certified 100% renewable offers.
- **Natural gas tariff comparison (`gas`)**: Compares natural gas offers (including regulated TUR) with automatic or explicit access tariff selection (`RL.1`, `RL.2`, `RL.3`).
- **Official OpenAPI active offers catalog (`offers`)**: Queries `/api/APIPublica/ofertas?fecha=dd/MM/yyyy` with supply-type, text, renewable, and no-permanence filtering.
- **Official OpenAPI regulatory parameters (`params`)**: Queries `/api/APIPublica/parametros?fecha=dd/MM/yyyy`, preserving raw text values and parsing Spanish comma decimals into `value_numeric` when valid without fabricating `0` for non-numeric values.
- **PVPC latest pricing date (`pvpc-date`)** and **Spanish provinces (`provinces`)**: Quick lookups for the latest PVPC date and Spanish province postal code prefixes.
- **Hardened read-only stdio MCP server (`mcp`)**: Exposes 6 read-only tools (`readOnlyHint: true`, `destructiveHint: false`, `idempotentHint: true`, `openWorldHint: true`) with bounded frame sizes, recursive duplicate-key rejection, active request ID collision rejection, cancellation/timeout separation, and pre-I/O argument validation.
- **Portable zero-dependency binary**: Pure Go standard library (`go 1.24`, `CGO_ENABLED=0`, embedded `time/tzdata`, Unix `SIGPIPE` handling).

## Installation

### From source (Go 1.24+)

```bash
go install github.com/AbrahamCete/comparador-energia-cli/cmd/comparador-energia@latest
```

Or build locally:

```bash
CGO_ENABLED=0 go build -o comparador-energia ./cmd/comparador-energia
```

### Release binaries

Prebuilt archives for Linux, macOS, and Windows (`amd64` and `arm64`) with SHA-256 `checksums.txt` are published on GitHub Releases via GoReleaser.

## CLI Usage

Data commands and `version` emit JSON to stdout by default. Pass `--human` for ANSI/C1/BiDi-sanitized terminal tables.

```bash
# Compare 2.0TD electricity tariffs in Madrid (3.5 kW, 2600 kWh/year)
comparador-energia electricity --postal-code 28001 --power 3.5 --consumption 2600 --human

# Compare electricity with explicit P1/P2/P3 consumption and renewable-only filter
comparador-energia electricity --postal-code 08001 --power-p1 4.6 --power-p2 4.6 \
  --consumption-p1 800 --consumption-p2 700 --consumption-p3 1500 --green-only

# Compare natural gas tariffs (auto-selects RL.2 for 6000 kWh/year)
comparador-energia gas --postal-code 28001 --consumption 6000 --human

# Query CNMC OpenAPI active offers catalog for a date (YYYY-MM-DD or dd/MM/yyyy)
comparador-energia offers --date 2026-12-17 --type electricity --limit 10

# Query CNMC OpenAPI regulatory parameters
comparador-energia params --date 2026-12-17 --group Electricidad --limit 20 --human

# Latest PVPC pricing date & Spanish provinces
comparador-energia pvpc-date --human
comparador-energia provinces --query Madrid --human

# Version and help
comparador-energia version
comparador-energia help electricity
```

### Exit Codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Upstream, network, rate-limit (`403`/`429`), malformed response, timeout, or stdout write error |
| `2` | Invalid arguments, flags, numeric/date/postal bounds, or invalid `COMPARADOR_ENERGIA_BASE_URL` |
| `3` | Resource not found (`HTTP 404`) |

## MCP Server (`comparador-energia mcp`)

Configure your MCP client to spawn the local binary over stdio:

```json
{
  "mcpServers": {
    "comparador-energia": {
      "command": "comparador-energia",
      "args": ["mcp"]
    }
  }
}
```

### Read-only MCP Tools

| Tool | Endpoint | Description |
| --- | --- | --- |
| `energia_compare_electricity` | `/api/publico/ofertas/electricidad` | Compare 2.0TD electricity offers + PVPC by postal code, power, and consumption |
| `energia_compare_gas` | `/api/publico/ofertas/gas` | Compare natural gas offers + TUR by postal code, consumption, and tariff (`RL.1`/`RL.2`/`RL.3`) |
| `energia_list_offers` | `/api/APIPublica/ofertas` | List active catalog offers from CNMC OpenAPI for a date |
| `energia_list_params` | `/api/APIPublica/parametros` | List regulatory parameters from CNMC OpenAPI for a date |
| `energia_pvpc_latest_date` | `/api/publico/preciosPVPC/ultimaFecha` | Fetch the latest available PVPC pricing date |
| `energia_list_provinces` | `/api/publico/provincias` | List Spanish provinces and postal code prefixes |

## Data Sources, Attribution, and Limitations

- **Source & License**: All data comes from **CNMC** (*Comisión Nacional de los Mercados y la Competencia*, `https://comparador.cnmc.gob.es`), licensed under **CC BY-SA 4.0**. Attribution: *CNMC, Comparador de Ofertas de Energía*.
- **Documented OpenAPI 3.0.1 vs. public web endpoints**:
  - Documented OpenAPI endpoints (`/api/v3/api-docs`): `GET /api/APIPublica/ofertas` and `GET /api/APIPublica/parametros`.
  - Public CNMC web comparator JSON endpoints: `GET /api/publico/ofertas/electricidad`, `GET /api/publico/ofertas/gas`, `GET /api/publico/provincias`, `GET /api/publico/listadoPerfiles`, and `GET /api/publico/preciosPVPC/ultimaFecha`. These power the official CNMC web comparator without authentication, but are not versioned under `/api/v3/api-docs` and may change upstream without notice.
- **Honest missing fields (no fabricated values)**:
  - CNMC's `/api/APIPublica/ofertas` endpoint frequently returns `nombreEmpresa: null` and `nombreMarca: null`. This CLI omits absent `company`/`brand` fields rather than inventing placeholder names.
  - In `/api/APIPublica/parametros`, `valor` is always preserved as `value_raw`; `value_numeric` is emitted only when the value parses cleanly as a finite Spanish comma-decimal or dot-decimal number (never fabricating `0` for text parameters).
  - For regulated PVPC electricity offers, CNMC computes a trailing 12-month historical estimate and returns `importeSegundoAnio: 0` upstream; this is preserved as reported with an explicit note.
- **2.0TD consumption split**: When calling `electricity` with only `--consumption` (without explicit `--consumption-p1`, `--consumption-p2`, `--consumption-p3`), consumption is split across P1/P2/P3 using default residential ratios (29% / 26% / 45%) and marked `consumption_split_mode: "estimated_default_29_26_45"`.
- **Network, Proxy, and Local Override Behavior**:
  - Standard Go `HTTPS_PROXY` / `HTTP_PROXY` / `NO_PROXY` environment variables are respected for normal upstream requests to `https://comparador.cnmc.gob.es/api`.
  - `COMPARADOR_ENERGIA_BASE_URL` is strictly restricted to ASCII `localhost` or loopback IPs (`127.0.0.1`, `[::1]`) without credentials, queries, fragments, or empty ports, intended solely for local testing. Setting it to an empty or whitespace-only string fails closed with exit code `2`. When active, its HTTP transport disables proxies (`Proxy: nil`) and enforces a loopback-only `DialContext`.
  - Cross-scheme and cross-origin redirects are blocked. Responses are bounded to 16 MiB decompressed, `403`/`429` fail immediately with zero retries, and `503`/transient network errors retry at most once with a bounded `Retry-After` cap (`<= 5s`).

## Development & Testing

```bash
gofmt -l .
go vet ./...
go test -race -cover -count=1 ./...

# Opt-in live verification against comparador.cnmc.gob.es
COMPARADOR_ENERGIA_LIVE=1 go test -v -count=1 -run TestLive ./...
```

## License

MIT License — Copyright (c) 2026 AbrahamCete. See [LICENSE](LICENSE).
