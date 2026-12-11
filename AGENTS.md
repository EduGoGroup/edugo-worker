# AGENTS.md — edugo-worker

> Detalle local. Reglas globales del ecosistema en `../../AGENTS.md` (no las repitas). El norte del
> proyecto está en `../../documentacion/AHORA.md`.
>
> **`docs/`, `plan-mejoras/`, `README.md` e `internal/bootstrap/DESIGN_RESOURCE_BUILDER.md` son historia**:
> describen el worker de antes del motor de flujos (procesadores, NLP, Mongo, cortacircuitos) y no se
> mantienen. Lo que vale es este fichero, `config/README.md`, `scripts/e2e/README.md` y el código.

## Propósito

**Worker de inferencia** de EduGo. No expone API HTTP de negocio: consume mensajes de **RabbitMQ** que
publica `edugo-api-learning` y hace el trabajo pesado con un modelo (Ollama local o un proveedor por API).
No tiene base de datos: lo que lee y escribe pasa por la API interna de learning (M2M, con un JWT de
servicio); los ajustes de cada escuela los lee de academic. No está desplegado en Cloud Run (decisión de costo).

Corre **tres flujos**, uno por carril, sobre un mismo motor (ADR 0051 del ecosistema):

| Flujo | Evento (`event_type`) | Cola | Qué hace |
|---|---|---|---|
| material | `material.assessment_requested` | `edugo.material.assessment.requested` | del PDF de un material saca el borrador de una evaluación: porciona, resume, propone preguntas por tipo, verifica, deduplica, puntúa y entrega |
| revisión | `attempt.review_requested` | `edugo.attempt.review_requested` | revisa las respuestas abiertas y cortas de un intento, bajo un candado, y propone o cierra la nota |
| preparación | `question.prep_requested` | `edugo.question.prep_requested` | prepara una pregunta abierta o corta (criterios o lista de respuestas) antes de que nadie la conteste |

Además, un **planificador del rescate** (`internal/application/rescue`) pide a learning, cada
`ai_rescue.sweep_interval`, el barrido que republica lo que quedó aparcado o huérfano (ADR 0050).

## Arquitectura

```
cmd/main.go                  arranque: recursos, topología de RabbitMQ, un supervisor por carril, apagado
cmd/llm-harness/             arnés de medida (banco, material, revisión, preparación); no es producción
config/                      config.yaml y config-<ambiente>.yaml; policy-<ambiente>.json (la política)
internal/
  config/                    configuración (YAML + variables); hosts de inferencia, rescate, re-suscripción
  policy/                    la política de inferencia: hosts, ejecutores y, por flujo, sus pasos
                             (intentos, timeouts, topes de salida, temperatura del reintento)
  flow/                      el motor: pasos, resultados cerrados, reintentos, aparcado y cierre
    material/ review/ prep/  los tres flujos; cada uno declara sus pasos y traduce sus errores a causas
  bootstrap/                 ResourceBuilder (limpieza LIFO), montaje de los flujos y de los ejecutores,
                             ganchos del consumidor, puerta de salud por host
  application/
    processor/               registry.go (enruta por event_type), processor.go (la interfaz) y
                             failure_report.go (el aviso a learning del evento ilegible y el «no aplica»)
    rescue/                  el planificador del barrido
  client/                    AuthClient (identity) y m2m/ (learning: revisión, preparación, material,
                             rescate, y academic: ajustes de escuela)
  llm/                       proveedores (ollama/, api/), prompts, esquemas, tope de inferencias
                             (inferencecap/) y la sonda de salud (readiness/)
  materialpipeline/ chunking/ openended/ shortanswer/ questionprep/ assessmentimport/ schoolsettings/
                             la lógica de dominio que usan los flujos
  infrastructure/
    messaging/lane/          el supervisor de un carril: conexión y consumidor propios, re-suscripción
    pdf/                     extracción de texto y, con el interruptor, las imágenes de cada página
    http/ health/ metrics/ ratelimiter/ shutdown/
test/integration/            pruebas con RabbitMQ de testcontainers (etiqueta `integration`)
scripts/e2e/                 guiones de punta a punta contra el entorno local
```

### La cola es solo transporte

El consumidor entrega, confirma y manda a la cola muerta lo ilegible, **a la primera**. No hay reintentos de
la cola, ni clasificador de errores, ni lectura del contador de entregas:

- Los reintentos, el aparcado y el cierre son del **motor**, con los números de la política. Un flujo solo
  devuelve error si el evento es ilegible; todo lo demás lo cierra él y confirma el mensaje.
- `bootstrap.WithTransportHooks` pone el predicado `EveryErrorIsFinal` (cualquier error del handler es
  definitivo) y la línea `Mensaje enviado a la cola muerta`. `config.DLQConfig.ToShared` fija `MaxRetries` en 0.
- Un error que llega con el contexto cancelado (un apagado) **no** mata el mensaje: vuelve a su cola.
- El predicado no puede ser `nil`: con `nil` lo ilegible muere como `max_retries` y un apagado manda el
  mensaje a la cola muerta.

### Hosts, ejecutores y carriles

El modelo no sale de la configuración sino de la **política** (`config/policy-<ambiente>.json`; el molde, en
`internal/policy/default.json`):

- **Host**: una máquina de inferencia (`hosts.<host>` en la política; su `base_url`, `max_in_flight`,
  `keep_alive` y timeouts, en `llm.hosts.<host>` del YAML). Cada host tiene su turno de inferencia y su sonda
  de salud (`probe`).
- **Ejecutor**: un modelo en un host con una clase (`generate` o `embed`) y sus topes de salida por llamada
  (`executors.<nombre>`).
- **Asignación por carril**: cada flujo dice qué ejecutor usa para cada clase (`flows.<flujo>.executors`).
  Así un worker puede usar un modelo distinto por carril.
- El modo `api` de una escuela usa el proveedor de pago (`llm.api`, solo Anthropic).

Cuando la sonda de un host falla, su puerta se cierra: los carriles que lo usan dejan de consumir y el
planificador del rescate salta el tic. Los mensajes esperan en su cola; no mueren.

## Cómo correr y testear

`Makefile` (set propio del worker, distinto al de las APIs):

- `make build` deja el binario en `bin/`. `make run` o `go run cmd/main.go`.
- `make test` / `make test-coverage` / `make lint` / `make fmt`.
- `make lint` **falla de verdad**: sale con error si `golangci-lint` no está instalado (`make tools`) o
  si hay hallazgos. El `.golangci.yml` lleva `build-tags: [integration]`, así que también lintea
  `test/integration/`.
- **Dependencia de sistema: Poppler** (`pdftoppm` y `pdfimages`), solo con
  `material_pipeline.images_enabled` encendido (AR-PDF.4; apagado por defecto). Encendido sin Poppler, el worker
  no arranca y el error nombra el programa. En la Mac, `brew install poppler`; en Debian/Ubuntu,
  `apt install poppler-utils`. El `Dockerfile` no lo instala.
- Configuración por variables: `RABBITMQ_URL`, `SERVICE_JWT_SECRET`, `API_LEARNING_BASE_URL`,
  `API_ACADEMIC_BASE_URL`, `LLM_*`, `AI_RESCUE_*`, `MATERIAL_PIPELINE_*` (los nombres exactos, en
  `internal/config/loader.go`); el resto de la configuración, con el prefijo `EDUGO_WORKER_`
  (`config/README.md`). No usa `POSTGRES_*`, `MONGODB_*` ni `OPENAI_API_KEY`.

### Gates antes de cada PR (todos en verde, en local, sin pipe)

1. `make ci-local`: `fmt`, `vet`, `lint`, `test-unit` y `vuln` (govulncheck).
2. `GOWORK=off go build ./...` y `GOWORK=off go test -race ./...`.
3. **Integración: gate local obligatorio.** No corre en CI (decisión del dueño, plan 054 S.6), así que
   nadie más la va a correr por ti:

   ```bash
   RUN_INTEGRATION_TESTS=true GOWORK=off make test-integration
   ```

   Requiere Docker (testcontainers levanta RabbitMQ) y **Poppler**: los tests de las imágenes de cada página
   (`internal/infrastructure/pdf/images_integration_test.go`) corren `pdftoppm` y `pdfimages` de verdad y fallan
   sin ellos. Solo esa parte, sin Docker:
   `GOWORK=off go test -count=1 -race -tags=integration ./internal/infrastructure/pdf/...`.
   El target ya fuerza `GOWORK=off` y `RUN_INTEGRATION_TESTS=true`, y falla si Docker no responde. Si falla por un timeout con la máquina
   cargada, se reintenta; si el fallo es real, se arregla antes del PR.
4. Los guiones, sin red: `python3 -m unittest discover -s scripts/e2e/tests -v` (`make ci-local` no los
   mira).

La CI del PR es un solo workflow, `ci.yml` (tests con `-race`, govulncheck, lint y build de Docker).

## Métricas

`internal/infrastructure/metrics` declara siete y las siete tienen quien las escriba:

| Métrica | Etiqueta | Qué dice |
|---|---|---|
| `worker_local_inference_paused` | `host` | 1 si la puerta de ese host está cerrada (Ollama no responde); una serie por host con sonda, desde su primer cambio de estado |
| `worker_lane_subscribed` | `lane` | 1 si el carril está suscrito a RabbitMQ |
| `worker_inference_wait_seconds` | `limiter` | cuánto esperó una llamada o un mensaje su turno de inferencia |
| `worker_rate_limiter_waits_total`, `worker_rate_limiter_wait_duration_seconds`, `worker_rate_limiter_allowed_total`, `worker_rate_limiter_tokens_available` | `event_type` | el limitador de entrada por tipo de evento |

Los flujos todavía no tienen métricas propias (MEJ-19 del ecosistema): lo que hacen se lee en el log.

## Convenciones y gotchas locales

- **Sin servidor HTTP de negocio**: `infrastructure/http` y `health` son para liveness y métricas.
- **Esquemas de eventos**: el contrato de los mensajes es compartido (`edugo-shared/messaging/events`) y se
  valida contra JSON Schema en `edugo-infrastructure/schemas`. No inventes campos.
- **Un flujo nuevo** implementa la interfaz de `processor.go`, se monta en `internal/bootstrap` y se
  registra en el `ProcessorRegistry` (`WithProcessors`); sus pasos y sus números van a la política, no al
  código. No reintenta por su cuenta ni devuelve error salvo por un evento ilegible.
- **Los prompts, los esquemas y `request_bytes.golden.json` son contrato medido**: no se tocan sin una
  ficha que lo diga (ADR 0048: la salida de un modelo se mide, no se prueba).
- **AuthClient** (`client/`) llama a la API de identity; tiene caché con TTL.
- **`scripts/e2e/`**: los guiones de inyección de punta a punta (Python, solo biblioteca estándar), con
  guarda de entorno local; uso en `scripts/e2e/README.md`. Solo los casos sin modelo pueden ser gate.
- Reglas globales: código en inglés, logs y documentación en español, fechas en UTC.
