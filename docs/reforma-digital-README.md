# comparador-energia-cli

[comparador-energia-cli](https://github.com/AbrahamCete/comparador-energia-cli), de AbrahamCete (MIT):
consulta del **Comparador de Ofertas de Energía de la CNMC** (`comparador.cnmc.gob.es`, datos bajo
licencia **CC BY-SA 4.0**), con salida JSON en las órdenes de datos y versión (`--human` para texto
sanitizado, `help` en texto plano y `mcp` en JSON-RPC 2.0 por stdio) y códigos de salida estables
(`0`, `1`, `2`, `3`). Incluye comparativa de tarifas de electricidad 2.0TD y PVPC (`electricity`),
comparativa de gas natural RL.1/RL.2/RL.3 y TUR (`gas`), catálogo oficial de ofertas activas
(`offers`), parámetros regulatorios (`params`), última fecha de precios PVPC (`pvpc-date`),
provincias (`provinces`) y servidor MCP (`mcp`). Genera binarios autónomos de Go (`CGO_ENABLED=0`,
sin dependencias externas) para Linux, macOS y Windows; para instalarlo en local, sigue su README.

No necesita cuenta ni clave de API y no guarda sesiones, cookies ni ficheros locales. Solo realiza
peticiones HTTP `GET` de solo lectura: ninguna orden contrata, modifica datos ni realiza trámites.
Bloquea redirecciones que cambien de esquema, host o puerto, y nunca intenta eludir protecciones
anti-bot ni CAPTCHAs.

`comparador-energia mcp` ejecuta un servidor MCP por stdio con seis herramientas de solo lectura
(`readOnlyHint: true`, `destructiveHint: false`, `idempotentHint: true`, `openWorldHint: true`):
`energia_compare_electricity`, `energia_compare_gas`, `energia_list_offers`, `energia_list_params`,
`energia_pvpc_latest_date` y `energia_list_provinces`. Un agente lo arranca en local con
`{"command": "comparador-energia", "args": ["mcp"]}`.

## Límites y fuente de datos

- **Endpoints OpenAPI y web públicos**: `offers` (`/api/APIPublica/ofertas`) y `params`
  (`/api/APIPublica/parametros`) usan los endpoints documentados en OpenAPI 3.0.1 (`/api/v3/api-docs`).
  `electricity` (`/api/publico/ofertas/electricidad`), `gas` (`/api/publico/ofertas/gas`),
  `pvpc-date` (`/api/publico/preciosPVPC/ultimaFecha`) y `provinces` (`/api/publico/provincias`)
  consultan los endpoints JSON públicos sin autenticación del comparador web oficial de la CNMC, que
  no están versionados en OpenAPI y pueden variar sin aviso previo.
- **Sin datos inventados**: `/api/APIPublica/ofertas` suele devolver `nombreEmpresa: null` y
  `nombreMarca: null`; la CLI omite esos campos en lugar de fabricarlos. En `params`, conserva
  `value_raw` y solo rellena `value_numeric` si el texto es un número válido (incluidos decimales con
  coma española), sin inventar `0`. Si `electricity` recibe solo `--consumption`, reparte P1/P2/P3 con
  proporciones residenciales por defecto (29%/26%/45%) y lo indica en `consumption_split_mode`.
- **Red, proxy y pruebas locales**: respeta `HTTPS_PROXY`/`HTTP_PROXY` en consultas normales a la
  CNMC. `COMPARADOR_ENERGIA_BASE_URL` está restringido a `localhost` ASCII o IPs loopback
  (`127.0.0.1`, `[::1]`) sin credenciales, query ni fragmento; definido vacío falla en cerrado (código
  `2`), desactiva proxies y exige conexiones exclusivamente loopback.
- **Límites de transporte**: tope de 16 MiB descomprimidos, validación estricta de UTF-8 y JSON sin
  claves duplicadas, cero reintentos ante `403`/`429` y como máximo un reintento acotado (`<= 5s`) ante
  `503` o fallos transitorios de red.
- **Atribución**: Comisión Nacional de los Mercados y la Competencia (CNMC), Comparador de Ofertas de
  Energía (`https://comparador.cnmc.gob.es`), licencia CC BY-SA 4.0.

## Solapes

No se ha encontrado otro CLI ni servidor MCP del Comparador de Ofertas de Energía de la CNMC en
`packages/` ni en `clis/`.

## Al mover `upstream/`

Al revisar un bump en `upstream/`, comprueba que `listTools()` y `handleToolCall()` en
`internal/mcp/server.go`, junto con `DefaultBaseURL` y los métodos `GET` en `internal/cnmc/client.go`,
mantienen únicamente consultas de solo lectura y que `go.mod` sigue sin dependencias externas.
