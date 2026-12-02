# EuroClear Instant

[🇬🇧 Read in English](README.md)

Motor distribuido de pagos **SEPA Instant (ISO 20022)** con **Verification of Payee (VoP)**,
cribado previo de sanciones, orquestación durable del plazo de 10 segundos con **Temporal**,
**libro mayor de doble entrada inmutable + Transactional Outbox**, streaming CDC con
Debezium/Redpanda, detección de fraude en paralelo y reconciliación 24/7.

> [!NOTE]
> Proyecto educativo de portfolio. **No está afiliado a Euroclear SA/NV**, al European Payments
> Council ni a ningún esquema de pagos, y nunca mueve dinero real: todos los bancos son simulados.

## Por qué

Bajo el Reglamento (UE) 2024/886 (Reglamento de Pagos Instantáneos), los proveedores de servicios
de pago de la zona euro deben ejecutar transferencias instantáneas 24/7/365 en menos de 10 segundos
(o revertirlas), realizar una Verification of Payee gratuita antes de la autorización y cribar a
diario su base de clientes contra las listas de sanciones de la UE. Una transferencia instantánea
acreditada es irrevocable, por lo que un timeout de red mal gestionado o un reintento a ciegas
provoca pagos duplicados o descuadres contables. Este proyecto muestra cómo construir ese camino
con consistencia contable estricta, idempotencia, tolerancia a fallos y latencia predecible.

## Componentes

| Ruta | Stack | Responsabilidad |
|---|---|---|
| `services/payments` | Go | API de pagos, workers de Temporal, ledger de doble entrada, ISO 20022, banco simulado, consumidores de fraude y reconciliación |
| `services/vop` | Rust (axum/tokio) | Motor de coincidencia de nombres EPC VoP y cribado previo de sanciones |
| `services/console` | Next.js + TypeScript | Simulador de transferencias, inyector de fallos bancarios y visor de auditoría del ledger |
| `deploy/` | Docker Compose, Helm, k3s | Entorno local (WSL2), chart Helm umbrella y manifiestos de plataforma (CNPG, Debezium, Temporal, Cloudflare) |
| `infra/` | OpenTofu | Servidor Hetzner CCX33 k3s, firewall, Cloudflare Tunnel, DNS, WAF y Access |

## Inicio rápido

```bash
make help     # lista todos los objetivos
make test     # ejecuta todas las suites de tests
make cover    # exige >=95 % de cobertura de líneas por componente
```

El entorno local completo (Docker Engine en WSL2) está documentado en
[docs/local-development.md](docs/local-development.md).

## Estado del proyecto

Se construye por fases, con cada feature en su propia rama y pull request:

| Fase | Alcance | Estado |
|---|---|---|
| 0 | Fundaciones: monorepo, CI, entorno local | ✅ Completada |
| 1 | Ledger de doble entrada e ISO 20022 | ✅ Completada |
| 2 | VoP (Rust) y cribado de sanciones | ✅ Completada |
| 3 | Temporal, outbox/CDC, fraude y reconciliación | ✅ Completada |
| 4 | Consola | ✅ Completada |
| 5 | Plataforma de producción (Hetzner + k3s + Cloudflare) | ✅ Completada |
| 6 | Observabilidad, carga y evidencias de caos | ✅ Completada |
| 7 | ADRs, diagramas C4 y resultados medidos | ⏳ |

Consulta [CONTRIBUTING.md](CONTRIBUTING.md) para el flujo de trabajo y las puertas de calidad,
[docs/adr](docs/adr/README.md) para las decisiones de arquitectura,
[docs/results/load-baseline.md](docs/results/load-baseline.md) y
[docs/results/chaos-invariants.md](docs/results/chaos-invariants.md) para las evidencias medidas de carga y caos, y
[docs/runbooks](docs/runbooks/README.md) para los runbooks de operación y recuperación.
