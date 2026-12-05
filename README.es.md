# EuroClear Instant

[🇬🇧 Read in English](README.md)

Motor distribuido de transferencias **SEPA Instant (ISO 20022)** diseñado para el **Reglamento (UE) 2024/886** (Reglamento de Pagos Instantáneos): **Verification of Payee (VoP) en Rust** por debajo de 3 ms, **cribado previo de sanciones de la UE** fail-closed, orquestación durable de **10 segundos con Temporal**, **libro mayor de doble entrada inmutable en PostgreSQL + Transactional Outbox**, streaming **CDC con Debezium y Redpanda**, **detección de fraude atómica con Redis Lua**, **reconciliación 24/7 contra `camt.053`**, **Consola Next.js**, **observabilidad OpenTelemetry LGTM** y plataforma de producción endurecida sobre **Hetzner + k3s + Cloudflare Tunnel**.

> [!NOTE]
> Proyecto educativo de portfolio. **No está afiliado a Euroclear SA/NV**, al European Payments Council (EPC) ni a ningún esquema de pagos, y nunca mueve dinero real: todos los bancos receptores son simulados.

---

## Por qué existe este proyecto

Bajo el Reglamento (UE) 2024/886, los proveedores de servicios de pago (PSP) de la zona euro deben liquidar transferencias instantáneas **24/7/365 en menos de 10 segundos** (o revertirlas), ofrecer **Verification of Payee (VoP)** gratuita antes de la autorización del ordenante y cribar su base de clientes frente a las **listas de sanciones financieras de la UE**. Dado que una transferencia instantánea acreditada es irrevocable, un timeout de red mal gestionado, una doble escritura o un reintento a ciegas provocan **pagos duplicados**, **responsabilidad por fraude APP** o **descuadres silenciosos en el ledger**.

EuroClear Instant demuestra cómo construir ese flujo extremo a extremo con invariantes contables de suma cero forzadas en base de datos, orquestación determinista de flujos, degradación aislada, cobertura de tests ≥95 % en tres lenguajes y evidencias reproducibles de carga y caos.

---

## Arquitectura de alto nivel

```mermaid
flowchart LR
  user["Navegador / k6 / Chaos"] -->|"HTTPS / SSE"| cf["Cloudflare Edge<br/>(WAF + Access + Tunnel)"]
  cf --> console["Console<br/>(Next.js 16 BFF + UI)"]
  console -->|"REST + traceparent"| api["payments-api<br/>(Go 1.27)"]
  api -->|"VoP <3ms (fail-open NOAP)"| vop["vop-service<br/>(Rust 1.100 axum)"]
  api -->|"Sanciones <1ms (fail-closed)"| redis["Redis 8<br/>(Sanciones + Fraude Lua)"]
  api -->|"Doble entrada ACID + Outbox"| pg["PostgreSQL 16/19<br/>(Triggers Suma Cero)"]
  api -->|"Inicia SCTInstPayment"| temp["Temporal +<br/>payments-worker"]
  temp -->|"pacs.008 / pacs.028 / pacs.004"| bank["bank-simulator<br/>(PSP ISO 20022)"]
  pg -->|"WAL lógico"| dbz["Debezium Server"] --> rp["Redpanda<br/>(payments.events.v1)"]
  rp --> fraud["fraud-detector<br/>(Go + Redis Lua)"]
  recon["reconciliation<br/>(Motor 24/7)"] -->|"REPEATABLE READ y camt.053"| pg
  recon --> bank
```

Consulta [docs/architecture/c4-and-sequences.md](docs/architecture/c4-and-sequences.md) para los **niveles C4 1–3** y los **3 diagramas de secuencia transaccionales** (camino feliz, protocolo ante timeout de 12 s / estado `uncertain` y ciclo de vida del hold de doble entrada), y [docs/architecture/iso20022-glossary.md](docs/architecture/iso20022-glossary.md) para el glosario ISO 20022 / EPC VoP.

---

## Evidencias medidas y puertas de calidad

Todas las métricas provienen de ejecuciones locales reales (WSL2 / Docker Engine en Linux, 12 vCPU) y de CI — sin cifras inventadas ni extrapolaciones no verificadas:

| Dimensión | Resultado medido | Evidencia y reproducibilidad |
|---|---|---|
| **Cobertura de tests (umbral CI ≥ 95 %)** | **Go:** `95,0 %` (`2.970/3.126`) · **Rust:** `97,10 %` (`4.453/4.586`) · **Console TS:** `99,07 %` líneas / `100 %` funcs / `90,44 %` ramas | `make cover` · [ADR-0007](docs/adr/0007-95-percent-line-coverage-policy.md) |
| **Precisión VoP (1.000 pares)** | **0,00 %** falsos `MTCH` (`0/400`) · **0,00 %** falsos `CMTC` (`0/400`) · **0,00 %** falsos `NMTC` (`0/600`) · **100 %** invariante de privacidad | `make vop-bench` · [vop-benchmark.md](docs/results/vop-benchmark.md) |
| **Latencia de matching VoP** | Criterion release: **`1,015 µs`** (persona física) / **`2,600 µs`** (empresa) · HTTP vía `payments-api` a 100 TPS: **`p99 = 2,25 ms`** (SLO `< 5 ms`) | `make vop-bench` · [vop-benchmark.md](docs/results/vop-benchmark.md) |
| **Carga sostenida (k6)** | Smoke 20 TPS: **`0,00 %` errores**, inicio `p50 = 27,45 ms` / `p99.9 = 207,32 ms`, E2E `p99 = 1,26 s` · Estrés 100 TPS (22.739 reqs): **`0,00 %` errores HTTP**, `0 €` descuadre (techo honesto single-node ~40 TPS E2E documentado) | `SMOKE=1 make load` · [load-baseline.md](docs/results/load-baseline.md) |
| **SLA ante timeout de 12 s y partición** | **`100 %`** reversión `< 10 s` en partición · **`100 %`** guarda `uncertain` `< 10 s` en cuelgue de 12 s · **`0`** pagos duplicados ante reintentos `Idempotency-Key` | `make load-timeout` · [load-baseline.md](docs/results/load-baseline.md) |
| **Caos e invariantes contables** | Full-drain limpio (`N=500`, Toxiproxy `5ms ± 5ms` en `redis`, 2 `SIGKILL` al worker): **`0 €` descuadre**, **`0`** roturas de reconciliación, **`0`** violaciones SQL · Ráfaga 10k (`14.988` reqs, `2.500` tormentas de duplicados): **`0`** duplicados split-brain, **`0 €` descuadre** | `make chaos` · [chaos-invariants.md](docs/results/chaos-invariants.md) |
| **Cadena de suministro y K8s** | **83** manifiestos K8s 1.32 (`79` validados por esquema + `4` CRDs omitidos, `0` errores vía `kubeconform`) · PSA `restricted` en `euroclear` y `cloudflare` · `NetworkPolicy` default-deny · **0 CVEs CRITICAL con fix** (Trivy) · SBOM SPDX (Syft) + firmas keyless Sigstore Cosign | `.github/workflows/{ci,images,deploy}.yml` · [ADR-0006](docs/adr/0006-single-node-k3s-helm-cloudflare-tunnel.md) |

---

## Estructura del repositorio

| Ruta | Stack | Responsabilidad |
|---|---|---|
| [`services/payments`](services/payments) | Go 1.27 | `payments-api`, `payments-worker`, `bank-simulator`, `fraud-detector`, `reconciliation`, `ledgerctl`, `healthcheck`, validación XSD ISO 20022, ledger de doble entrada, workflows Temporal |
| [`services/vop`](services/vop) | Rust 1.100 | `vop-core` (Unicode NFKD + JW/OSA/Fonética + `vop-rules.toml`), `vop-service` (axum + circuit breaker por PSP), `sanctions-screener` (XML EU FSF -> Redis) |
| [`services/console`](services/console) | Next.js 16 + TS | Proxy BFF (W3C `traceparent`, SSE en vivo), simulador (`MTCH`/`CMTC`/`NMTC`/`NOAP`), inyector de fallos, visor de auditoría del ledger y reconciliación, Playwright E2E |
| [`contracts/`](contracts) | OpenAPI, XSD, JSON Schema | XSDs ISO 20022 (`pacs.008`, `pacs.002`, `pacs.004`, `pacs.028`, `camt.056`), especificaciones OpenAPI 3.1 y esquema `payments.events.v1` |
| [`deploy/`](deploy) | Docker Compose, Helm, k3s | Entorno local WSL2 (`compose.yaml`, `compose.dev.yaml`, `compose.chaos.yaml`), chart Helm umbrella, manifiestos CNPG / Debezium / Temporal / OTel / Cloudflare |
| [`infra/tofu/`](infra/tofu) | OpenTofu 1.9 | Provisión de Hetzner CCX33 (Ubuntu 24.04 endurecido + k3s), firewall (`22/tcp` solo CIDR admin), Cloudflare Tunnel, 5 CNAMEs DNS, WAF y Cloudflare Access |
| [`tests/`](tests) | k6, Go, CSV, Hurl | Dataset VoP de 1.000 pares, suites k6 sostenida y timeout 12 s, driver de caos en Go + tests unitarios, smoke tests de producción |

---

## Inicio rápido (WSL2 / Docker Engine nativo en Linux)

```bash
# 1. Levantar el stack completo (PostgreSQL 19, Redis 8, Redpanda, Temporal, Debezium, Go/Rust/Next.js + Grafana LGTM)
make up

# 2. Ejecutar una pasada de cribado de sanciones UE (obligatorio: el cribado es estrictamente fail-closed)
make sanctions-run

# 3. Verificar la salud extremo a extremo de todos los servicios y Grafana
OBS=1 make smoke
```

- **Consola web:** `http://localhost:23000`
- **Grafana LGTM (Dashboards + Trazas Tempo):** `http://localhost:23001` (`admin` / `admin`)
- **Temporal UI:** `http://localhost:28233` · **Redpanda Console:** `http://localhost:28088`

### Comandos principales

```bash
make help          # lista todos los objetivos del Makefile
make lint          # Go (golangci-lint), Rust (clippy/fmt/deny), Web (eslint/tsc), OpenTofu (tflint) y Helm (kubeconform)
make test          # Go (-race, incl. driver de caos), Rust (incl. eval VoP de 1.000 pares), Vitest
make cover         # exige >=95 % de cobertura por componente (Go, Rust, Console)
make vop-bench     # ejecuta evaluación VoP de 1.000 pares + micro-benchmarks Criterion
SMOKE=1 make load  # ejecuta prueba de humo k6 SEPA Instant + ledgerctl verify
make load-timeout  # verifica SLA ante partición y timeout bancario de 12 s con k6
make chaos         # ejecuta suite de caos con Toxiproxy + duplicados + SIGKILL al worker
make down          # detiene los contenedores (mantiene los volúmenes locales)
```

Rust se ejecuta de forma transparente dentro de la imagen oficial pineada mediante `scripts/cargo.sh` si no hay toolchain local instalada. Consulta la guía completa en [docs/local-development.md](docs/local-development.md).

---

## Mapa de documentación

- **Decisiones de arquitectura (ADRs, formato MADR 4):** [docs/adr/README.md](docs/adr/README.md)
  - [ADR-0001](docs/adr/0001-go-payments-rust-vop.md) — Core de pagos en Go + VoP en Rust (vs Java 25 Virtual Threads)
  - [ADR-0002](docs/adr/0002-immutable-ledger-outbox-debezium.md) — Ledger de doble entrada inmutable + Transactional Outbox con Debezium
  - [ADR-0003](docs/adr/0003-temporal-10s-deadline-compensation.md) — Temporal para el plazo de 10 segundos y compensaciones
  - [ADR-0004](docs/adr/0004-uncertain-outcome-protocol-vop-degradation.md) — Protocolo `uncertain`, degradación VoP (`NOAP`) y sanciones fail-closed
  - [ADR-0005](docs/adr/0005-parameterised-versioned-vop-rules.md) — Reglas VoP parametrizadas y versionadas (`vop-rules.toml`)
  - [ADR-0006](docs/adr/0006-single-node-k3s-helm-cloudflare-tunnel.md) — k3s single-node + Helm + Cloudflare Tunnel para producción
  - [ADR-0007](docs/adr/0007-95-percent-line-coverage-policy.md) — Política de cobertura ≥95 % por componente
- **Arquitectura y dominio:** [Diagramas C4 (niveles 1–3) y secuencias](docs/architecture/c4-and-sequences.md) · [Glosario ISO 20022 y EPC VoP](docs/architecture/iso20022-glossary.md)
- **Resultados medidos:** [Precisión y latencia VoP](docs/results/vop-benchmark.md) · [Carga k6 y timeout 12 s](docs/results/load-baseline.md) · [Caos e invariantes contables](docs/results/chaos-invariants.md)
- **Demo y entrevista técnica:** [Guion de demo de 90 s y defensa técnica (preguntas clave)](docs/demo-and-interview-guide.md)
- **Operación y seguridad:** [Desarrollo local](docs/local-development.md) · [Gestión de secretos (SOPS + age)](docs/secrets-management.md) · [Runbooks SRE de producción](docs/runbooks/README.md) · [Guía de contribución](CONTRIBUTING.md)

---

## Hoja de ruta completada

Desarrollado incrementalmente en 8 fases, cada feature en su propia rama, con auditoría independiente y PRs fusionadas mediante squash en rama protegida:

| Fase | Alcance | Estado |
|---|---|---|
| 0 | Fundaciones: monorepo, puertas CI/CD, entorno local WSL2 | ✅ Completada |
| 1 | Ledger de doble entrada inmutable, contratos XSD ISO 20022, `ledgerctl` | ✅ Completada |
| 2 | Motor VoP en Rust (eval 1.000 pares), circuit breaker por PSP, cribado de sanciones UE | ✅ Completada |
| 3 | Orquestación Temporal 10 s, banco simulado, Debezium/Redpanda CDC, fraude Redis Lua, reconciliación 24/7 | ✅ Completada |
| 4 | Consola Next.js (BFF, SSE en vivo, UX VoP, inyector de fallos, auditoría ledger) + Playwright E2E | ✅ Completada |
| 5 | Plataforma de producción (OpenTofu Hetzner CCX33 + k3s + Helm + CNPG + Cloudflare Tunnel + Cosign/SBOM + Runbooks) | ✅ Completada |
| 6 | Trazas OpenTelemetry y dashboards Grafana, carga k6 y timeout 12 s, evidencias de caos 10k e invariantes | ✅ Completada |
| 7 | ADRs 0001–0007, diagramas C4/secuencia, glosario ISO 20022, benchmark VoP, guía de demo y defensa técnica | ✅ Completada |

## Licencia

[MIT](LICENSE).
