# Changelog

Todos los cambios notables en edugo-worker serán documentados en este archivo.

El formato está basado en [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
y este proyecto adhiere a [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Changed

- fix(material): lo que genera la IA cumple las reglas del editor de learning (AR-06.7c, tramo C). Una candidata de varias correctas pide 3 opciones y 2 correctas distintas (antes 2 y 1), y ninguna opción puede ir en blanco ni repetida, sin mirar mayúsculas ni espacios de los lados. La que no cumple se descarta sola y el resto de la generación sigue. Las reglas viven en `assessmentimport.CheckOptions` y `CheckCorrectAnswer`, y las usan el validador de candidatas y el del banco de medida, que antes las repetían. El banco pide la nota de corte de 1 a 100 (antes desde 0) y su prompt (`BuildGenerationPrompt`) dice lo mismo que el validador: cambia el cuerpo de `generate_assessment` en `request_bytes.golden.json`. El prompt de producción no cambia. **Se integra antes que su par de learning**: al revés, una candidata floja tumbaría la entrega entera con 422.

- refactor(rabbitmq)!: la topología de intercambios, colas y colas muertas sale de `rabbit.EduGoLanes()` (`edugo-shared/messaging/rabbit v0.900.3`, AR-06.19f). `setupRabbitMQ` llama a `conn.EnsureLanes(rabbit.EduGoLanes())` y cada carril (`review`, `prep`, `material`) toma su cola y cola muerta de esa lista. Se eliminan `messaging.rabbitmq.queues`, `messaging.rabbitmq.exchanges`, `messaging.rabbitmq.dlq.dlx_exchange`, `messaging.rabbitmq.dlq.dlx_routing_key` (`QueuesConfig`, `ExchangeConfig`, `GetQueuesConfigWithDefaults`, `GetExchangesConfigWithDefaults`, `PrepDLQName`, `MaterialAssessmentDLQName`) y la variable `MATERIAL_ASSESSMENT_REQUESTED_QUEUE`; queda solo `dlq.enabled`.

- refactor(worker)!: la cola es solo transporte; sale lo que quedó sin uso (AR-WORKER.4, CA-WORKER.11, ADR 0051). Se borran el clasificador del worker y su envoltorio de reintentos (`processor/retry.go`: `classifyError`, `IsPermanent`, `WithRetry`, `DefaultRetryConfig`) y la dependencia `edugo-shared/resilience/retry`; el decorador `processor.FailureReportingProcessor` deja de leer el contador de entregas (`rabbit.DeliveryFromContext`): todo error del handler es la muerte del mensaje, un evento ilegible avisa `data` y cualquier otro, `service`. De los ganchos del consumidor queda uno, `bootstrap.WithTransportHooks`, sin gancho de reintento ni la línea `Mensaje fallido: se reintenta`, y la línea de la cola muerta pierde `retry`, `max_retries` y `backoff`. Config: se van `messaging.rabbitmq.dlq.max_retries`, `retry_delay` y `use_exponential_backoff` (`DLQConfig.ToShared` fija `MaxRetries` en 0) y `GetDLQConfigWithDefaults` pasa a `GetDeadLetterConfigWithDefaults`; se van los bloques `nlp` y `circuit_breakers`, `GetActiveNLPConfig` y la variable `OPENAI_API_KEY` (sigue montada en el workflow de despliegue, sin lector). Código muerto: `internal/infrastructure/nlp`, `internal/infrastructure/circuitbreaker`, `internal/application/dto`, `internal/domain/valueobject`, `messaging/consumer/event_consumer.go`, los 15 `.gitkeep`, el esqueleto de Gemini en `internal/llm/api`, `llm.InvalidOutputRetryTemperature` (el valor vive en la política), 14 métricas sin escritor (quedan 7) y `scripts/pipeline-043/requeue-material.sh`. Guiones: `R13` gana un tercer mensaje (una revisión legible de un intento que no existe no llega a la cola muerta), y `R12b`, `C1` y `PZ1` cambian la comprobación de la línea de reintento. Pruebas nuevas: `TestConsumerHooks_DeadLetterLineWithoutRetryFields`, `TestDLQConfig_NoRetries`, `TestLane_UnreadableDeadLettersAtOnce` y `TestLane_CancelledContextRequeues` (integración). `AGENTS.md` describe lo que hay.

- feat(config)!: configuración multi-host Ollama bajo `llm.hosts.<host>` y temperatura global `llm.temperature` (AR-WORKER.5, regla D5). Se reemplazan `LLMLocalConfig`/`LLMEmbedConfig` por `LLMHostConfig` (`base_url`, `max_in_flight`, `keep_alive`, `timeout`, `embed_timeout`, `ErrInvalidLLMHost`), se conserva el soporte de `LLM_LOCAL_BASE_URL`, `LLM_LOCAL_MAX_IN_FLIGHT` y `LLM_LOCAL_KEEP_ALIVE` para el host `local` más carga dinámica de hosts adicionales vía `EDUGO_WORKER_LLM_HOSTS_<HOST>_*` (validación de nombre y URL única tras normalizar `/` final), y se retiran las cinco variables `LLM_LOCAL_MODEL`, `LLM_LOCAL_WARMUP`, `LLM_EMBED_BASE_URL`, `LLM_EMBED_MODEL` y `LLM_EMBED_TIMEOUT` (los modelos y el warmup viven ahora en la política `internal/policy`). Actualizados `config.yaml`, `config-local.yaml`, `scripts/e2e/pause/run.py` y documentación.

- feat(material)!: «preguntar» va por tipo, una inferencia cada uno, con un consolidador en Go y un verificador por candidata (HU-WORKER.5, ADR 0052; deudas 180, 200 y 201 a la espera de que Jhoan lea la tabla). `propose_candidates` y `BuildProposeCandidatesPrompt` se borran (R-103). Por trozo, cinco llamadas en orden fijo (`propose_multiple_choice`, `propose_multiple_select`, `propose_true_false`, `propose_short_answer`, `propose_open_ended`), cada una con solo las reglas y el ejemplo de su tipo, como mucho 2 preguntas (la abierta, 1), la lista vacía como respuesta válida, su JSON Schema en `format` (`llm.ProposeSchema`: claves en orden, `question_type` fijo, `correct_answer` con la forma del tipo, `maxItems`) y su propio reintento de calidad: un tipo agotado no se lleva a los otros cuatro, y el trozo queda sin preguntas solo si fallan los cinco. `materialpipeline.Consolidate` junta las cinco listas y descarta lo que no cumple el contrato o no es del tipo pedido («tipo distinto del pedido»). Después, `verify_candidate` (`llm.BuildVerifyCandidatePrompt`, `llm.VerifySchema`, tope 256): una inferencia por candidata consolidada que dice si su respuesta marcada (la rúbrica, en la abierta) sale de las ideas del trozo; la rechazada no se guarda y queda entera en el log; la que el verificador no logra juzgar tras el reintento pasa, contada como «sin verificar»; un fallo de servicio sube transitorio. `llm.LLMProvider` cambia `ProposeCandidates` por `ProposeQuestions` y gana `VerifyCandidate` (Ollama y el proveedor por API, con el mismo prompt). Topes por tipo con la regla de la HU-MINT.1 sobre las corridas B1 y B2 en la Mac: 1024 para opción múltiple, selección múltiple y verdadero o falso, y 896 para respuesta corta y abierta. El dorado de los cuerpos cambia solo en «preguntar» y suma el verificador. El arnés `material` cuenta por tipo: trozos sin candidata propuesta y sin guardada, tipos agotados, y verificadas, rechazadas (enteras) y sin verificar. Trae las corridas A (dos), B1, B2 y B3 de la Mac; la tabla, en la hoja de evidencia de la HU.
- fix(material)!: el job de «generar evaluación desde el PDF» dice la verdad (HU-IA.5; bugs 0164 y 0159, deudas 165, 171 y 141). El worker ya no escribe `done`: toma el job con un PATCH `processing` (después de leer la política y el estado), late cada minuto mientras `Process` lo tiene, cierra la fase 1 con `processing`/1 y deja que la entrega lo cierre en `done`/2. Con el pipeline apagado el job pasa de `pending` a `failed` con «La generación con IA está apagada en esta escuela.»; sin ninguna seleccionada, un borrador rechazado, un PDF ilegible u otro permanente quedan `failed` con su motivo en español delante del detalle (tope de 1024 bytes); un fallo de servicio en el último reintento también cierra el job. Un job `processing` con la fase 1 hecha se reanuda en la fase 2; con el pipeline encendido, un `done` o un `failed` se confirman sin ningún PATCH. `m2m.ErrNoSelectedCandidates` tipa el 422 sin seleccionadas. Las funciones del trozo pasan a `material_pipeline_phase1.go` y lo nuevo a `material_pipeline_job_state.go`. El almacén del arnés copia la máquina nueva; el modo `material` mide lo mismo. Guiones: `M3` invertido (el job acaba `failed` y repetir da 202), la cota del borrador pasa a 20 y M1, M2 y M5 afirman que nunca se ve `done` bajo la fase 2. **Cambia el contrato M2M con learning: se integra junto con su PR.**

### Added

- feat(flow,policy): motor puro de flujos (`internal/flow`) y política de inferencia (`internal/policy`), sin ningún flujo encima todavía (AR-WORKER.3, CA-WORKER.3, ADR 0051). `internal/flow` aporta los cinco resultados cerrados (`Passed`, `Retryable`, `Fatal`, `Degraded`, `Waiting`, cero inválido), las cinco causas (`quality`, `time`, `service`, `data`, `unknown`), `FromError`, `Engine` (`New` con validación fila-`Spec`, `WithObserver`, `WithClock`, `Reasons()` con vocabulario cerrado), `Run` (tabla de transiciones completa sin sleeps ni reloj propio, tope independiente `unknown_cause.attempts`, aparcado sin gastar intento ante servicio, apagado `shutdown` o plazo `no_time_left`, y guarda `ErrInvalidResult`), `Children` (ejecución secuencial con persistencia `record` previa al siguiente hijo y parada en `ChildParked` o `ChildFlowFailed`) y `Close`. `internal/policy` carga y valida con `ErrInvalidPolicy` el JSON embebido (`default.json`) mezclado clave a clave con `config/policy-<ambiente>.json` (`policy-local.json`, `policy-cloud.json`), naciendo ya con hosts (`probe`, `turn_wait_max: null`, `warmup`, `timeouts_to_service: 4`, D2 y D3), ejecutores (`gen_main` con los 15 tipos de generación y los topes de `dev`, `embed_main`) y asignación por flujo (`material`, `review`, `prep`). Los topes de `ollama` pasan de constantes a `ollama.Config.OutputCaps`, alimentados por la política tanto en `bootstrap` (`LoadPolicy`, `WithPolicy`, techo contra `llm.local.timeout` y guarda de ejecutor `generate` único hasta la AR-WORKER.5) como en `cmd/llm-harness` (`-policy-env`, `runInfo.policy`). La sonda local de la AR-MINT.4 pasa a `hosts.<host>.probe` y se eliminan `llm.local.health.*`, `LLM_LOCAL_HEALTH_*` y `internal/config/local_health.go` (D1). El dorado `request_bytes.golden.json` no cambia.
- feat(resilience): puerta de salud local delante de Ollama y supervisor de re-suscripción por carril en RabbitMQ (AR-MINT.4, CA-MINT.8; MEJ-58, deuda 178). Nuevo paquete `internal/llm/readiness` (`Gate`, `NewVersionProbe` con `GET /api/version` sobre `llm.local.base_url` y `llm.embed.base_url`, sin inferencia) conectado a `inferencecap.Limiter` (`WithGate`, antes de hacer fila y saltada si `Hold` ya marcó el contexto), `ollama.Provider` y `ollama.Embedder` (`ReadinessKicker.Kick()` solo en errores de transporte sin cancelar contexto; nunca cierra por lentitud). Nuevo paquete `internal/infrastructure/messaging/lane` (`Supervisor`, `NewRabbitFactory`): conexión y consumidor propios por carril (`review`, `prep`, `material`) que re-suscriben con backoff exponencial al cerrarse el canal/conexión cancelando la suscripción previa; al apagar cierra la conexión antes de cancelar el contexto para evitar envíos falsos a DLQ. El barrido de rescate (`rescue.Sweeper.WithSkip`) se omite mientras la puerta local está cerrada, y al reabrir se relanza `Warmup` si `llm.local.warmup` está activo. Config nueva `llm.local.health.{enabled,interval,timeout,failures_to_pause}` (`LLM_LOCAL_HEALTH_*`, defaults `true`/`5s`/`3s`/`2`, `ErrInvalidLocalHealth`) y `messaging.rabbitmq.resubscribe.{initial_delay,max_delay}` (`RABBITMQ_RESUBSCRIBE_*`, defaults `1s`/`30s`, `ErrInvalidResubscribe`). Métricas nuevas `worker_local_inference_paused` y `worker_lane_subscribed{lane}`. Guion de arnés `scripts/e2e/pause/run.py` (`PZ1`/`PZ2` con proxy en loopback y `PZ3`).
- feat(llm): `keep_alive` explícito en toda petición a Ollama y calentamiento al arrancar (AR-MINT.3, CA-MINT.3). Config nueva `llm.local.keep_alive` (`LLM_LOCAL_KEEP_ALIVE`, por defecto `30m`, `config.DefaultLocalKeepAlive`; negativo es «para siempre», sin unidad no arranca) y `llm.local.warmup` (`LLM_LOCAL_WARMUP`, `true` en `config.yaml`). `ollama.Config.KeepAlive` y `ollama.EmbedConfig.KeepAlive`: el campo `keep_alive` va al final del cuerpo y solo si no es cero, así que el único cambio en las peticiones de hoy es el sufijo `,"keep_alive":"30m0s"` (lo fija `TestRequestBytes_OnlyKeepAliveAdded` contra el dorado de la AR-MINT.2, que no cambia). `(*ollama.Provider).Warmup` pide la carga del generador (prompt vacío, `done_reason` `load`, sin generar) con turno del tope local y deja un registro de tipo `warmup` (`llm.CallWarmup`, fuera de `llm.CallKinds`); un fallo envuelve `ollama.ErrWarmup`. El arranque lo lanza en segundo plano desde `WithLLMProvider`, un intento: «modelo cargado» con `load_duration_ms` o «calentamiento fallido; el worker sigue»; la limpieza lo cancela y espera. La línea de arranque suma `local_keep_alive` y `local_warmup`. El arnés: `-keep-alive` (por defecto el del worker) y `-warmup` (por defecto apagado); la carga va a la cabecera (`warmup`) junto a `keep_alive`, no a un caso. El modo `embed` del arnés no manda `keep_alive`.
- feat(llm): los tiempos de cada llamada a Ollama, en el log y en el arnés (AR-MINT.2, CA-MINT.2; deuda 199). Tipo nuevo `llm.ModelCall` con su observador `llm.ModelCallObserver` y la lista cerrada `llm.CallKind` (`generate_assessment`, `review_answer`, `prepare_question`, `judge_pair`, `check_criterion`, `extract_ideas`, `score_relevance`, `digest_summary`, `digest_ideas`, `propose_candidates`, `embed`). `ollama.Config.OnCall` y `ollama.EmbedConfig.OnCall`, como el `Limiter`: `nil` es la conducta de hoy. La respuesta de `/api/generate` y de `/api/embed` ya no tira los tokens, las duraciones ni `done_reason`; cada petición abierta deja un registro dentro del turno y antes de devolver, también en error (`repeat_limit`, `http_status`, `transport`, `decode`); una cancelada en la fila no. El worker escribe una línea «llamada a ollama» por llamada (Debug; Info con carga de 1 s o más, `done_reason` distinto de `stop` o un fallo), nunca con el prompt ni la salida. El arnés, en `bank` y `material`: `model_calls` por caso (el texto solo si el modelo no paró solo, si no es JSON o si la llamada se reintentó), `call_summary` y `call_markdown` por tipo, y `ollama_ps` en la cabecera. Ninguna petición cambia ni un byte: lo fija `request_bytes_test.go` con su dorado. El proveedor de pago no emite. Trae al historial las dos corridas de `mint` del 2026-12-05.
- feat(rescue): lo que falla en el carril de IA se reintenta solo y queda registrado (HU-IA.6, ADR 0050; bug 0158 y lo que quedaba del 0156). Cliente M2M nuevo `m2m.LearningRescueClient` con token propio (scope `ai_failures.rescue`) hacia `POST /api/v1/internal/ai-failures/report` y `/sweep` de learning. El registry va envuelto en `processor.FailureReportingProcessor`: cuando un mensaje de revisión o de preparación va a morir avisa a learning, de clase `data` si el error es permanente y de `service` si es el último reintento (`rabbit.DeliveryFromContext`); el material, un mensaje irrutable o uno sin id no avisan, y el aviso nunca cambia el error devuelto. Con la IA apagada, la revisión y la preparación (tras escribir `none`) avisan «no aplica» y siguen confirmando aunque el aviso falle. Planificador nuevo `internal/application/rescue`: cada `ai_rescue.sweep_interval` pide el barrido con los números de la configuración; un error se loguea y no lo detiene, y es lo primero que se para al apagar. Config nueva `ai_rescue` (`enabled`, `sweep_interval`, `min_age`, `max_retries`, `retry_backoff`, `job_pending_stale_after`) con variables `AI_RESCUE_*` y error tipado `ErrInvalidAIRescue`. Guiones: R12 invertido (sin reinyección a mano: el worker, con esperas cortas por variable, lo corrige solo y la fila acaba `resolved`) y `R14n` nuevo (sin modelo: el intento sin mensaje reaparece tras la edad mínima). **Pide el contrato de learning de la misma ficha: se integra junto con su PR.**
- feat(prep): la preparación de una pregunta acaba en «lista» o en «falló» (HU-IA.4, bugs 0139 y 0156, deuda 163). Un artefacto inválido, o un error de calidad (`llm.ErrLLMQuality`), se reintenta una vez a `llm.InvalidOutputRetryTemperature`; si persiste es `ErrInvalidPrep`, ahora permanente en `classifyError`, y la pregunta queda `failed` (PUT `prep-status` nuevo) antes de devolver el error. Un fallo de servicio deja `pending`. Con la IA apagada queda `none`. Una pregunta ya `ready` en el `prep-source` no vuelve a llamar al modelo (`preparación ya lista, no se repite`). `llm.PrepRequest.Temperature` nuevo, que Ollama respeta. Guiones: P3 invertido, P3n nuevo (sin modelo), R13 y P2 esperan `none`.
- feat(llm): tope de inferencias simultáneas contra el modelo (HU-IA.10). Paquete nuevo `internal/llm/inferencecap`: un limitador por backend (`local`, generación y embeddings contra Ollama; `api`, el proveedor de pago), en orden de llegada. El turno se pide justo antes de abrir la petición HTTP en los tres puntos de salida (`generateWith`, `Embed` y `complete`), así que la espera queda fuera del timeout de la llamada. La revisión toma el turno de su modo para todo el mensaje **antes** del candado y lo suelta en toda salida; el material, la preparación y los embeddings lo piden por llamada. Config nueva `llm.local.max_in_flight` (`LLM_LOCAL_MAX_IN_FLIGHT`, por defecto 1) y `llm.api.max_in_flight` (`LLM_API_MAX_IN_FLIGHT`, por defecto 4); un valor negativo no arranca. Histograma `worker_inference_wait_seconds` por limitador y una línea de log por turno. `prefetch_count` no cambia. Guion nuevo `scripts/e2e/concurrency/run.py` (caso `C1`, con modelo: se mide, no es gate).

### Changed

- chore(054): saneamiento de rojos heredados (plan 054, ola S). `make lint` falla de verdad: sin `|| echo`, sale con error si falta `golangci-lint` y propaga su código de salida (S.3, MEJ-07). `.golangci.yml` con `run.build-tags: [integration]`, `allow-parallel-runners` y sin recorte de hallazgos (`max-same-issues: 0`, `max-issues-per-linter: 0`), y los 3 `errcheck` de `test/integration/setup.go` que destapó (S.4). `make test-integration` fuerza `GOWORK=off` y `RUN_INTEGRATION_TESTS=true`, corre con `-race` y falla si Docker no responde; queda documentado como gate local obligatorio antes de cada PR (S.6).
- chore(054): homologación a Go 1.27.4 (plan 054, E3.6). Módulos de `edugo-shared` a la banda `v0.900.x` publicada en Go 1.27.4; `amqp091-go v1.16.0`, `prometheus/client_golang v1.25.0`, `client_model v0.6.3`, `ledongthuc/pdf` a la última y `testify v1.12.1`. golangci-lint `v2.14.0` con `.golangci.yml` (`version: "2"`) nuevo; `govulncheck v1.9.0` como paso de la CI y como `make vuln` (dentro de `ci-local` y `ci-docker`); `actions/checkout@v7` y `actions/setup-go@v7`; `GOWORK=off` en los workflows.
- feat(notifications): el worker delega la entrega al Notification Gateway (plan 020 F2.3, D13). Nuevo `client.ServiceTokenProvider` (firma service JWT M2M HS256 con `auth.ServiceJWTManager` de edugo-shared, con caché) y `client.NotificationDispatchClient` (HTTP POST a `/api/v1/internal/notifications/dispatch` con `Authorization: Bearer <service-jwt>`). Los processors `assessment.assigned` (N alumnos → 1 dispatch con N recipients), `assessment.attempt_recorded` (docente) y `assessment.reviewed` (alumno) ahora resuelven destinatarios y delegan; un fallo de dispatch (5xx/timeout) se propaga para que RabbitMQ reintente (la idempotencia del gateway evita duplicados). Log `dispatch_requested`.
- Config nueva `notification_gateway` (`base_url`, `timeout`, `service_jwt.{secret,issuer,audience,client_id,ttl}`).

### Removed

- `.github/workflows/test.yml` («Tests with Coverage»): terminaba en `startup_failure` en cada PR (bug 0088) y duplicaba a `ci.yml` con un umbral de cobertura de `0.0` (plan 054, S.2).
- `NotificationCreator` y todo SQL directo a `notifications.notifications` en el worker (migrado a edugo-api-platform en F2.2). El worker ya no escribe in-app ni tiene credenciales FCM/APNs.

### Tests

- test(notifications): cierre F2.4 — roundtrip cruzado worker→gateway a través del `NotificationDispatchClient` real (service JWT firmado) contra un httptest que simula `/api/v1/internal/notifications/dispatch`; verifica el contrato `DispatchRequest` (recipients/fan-out, type, resource_id, idempotency_key, push_data, source) y el header `Authorization`.

---

## [0.7.0] - 2025-12-24

### Tipo de Release: patch

- feat(fase-5): Mejoras a Integraciones Core - S3, PDF y NLP Multi-Provider (#36)

---

## [0.6.0] - 2025-11-25

### Tipo de Release: patch

- release: Auth centralizada Sprint 4 con WorkerAuthClient (#27)
- chore: actualizar infraestructura a v0.10.1

---

## [0.5.0] - 2025-11-22

### Tipo de Release: minor

- Release: Sprint Entities Adaptation v0.5.0 (#25)
- fix: corregir 2 errores finales de errcheck en material_summary_repository.go
- fix: corregir 7 errores adicionales de errcheck en material_event_repository.go
- fix: corregir 10 errores de errcheck (verificación de valores de retorno de error)
- test: re-ejecutar workflows después de fix en infrastructure
- docs(sprint-4): agregar sección PR a main (FASE 3 extendida)
- feat(sprint-4): completar FASE 1 - workflows reusables con stubs
- docs(sprint-4): agregar sección FASE 3 a lecciones aprendidas
- docs(sprint-4): completar Tarea 5 - plan de testing (stub)
- docs(sprint-4): completar Tarea 4 - documentación workflows reusables
- docs(sprint-4): actualizar SPRINT-STATUS tras Tarea 3
- refactor(sprint-4): completar Tarea 3 - migrar job test-coverage
- refactor(sprint-4): completar Tarea 2 - migrar job lint de ci.yml
- feat(sprint-4): completar Tarea 1 con stub - workflows reusables
- docs(sprint-4): inicializar SPRINT-4 FASE 1
- docs(sprint-4): agregar lecciones aprendidas de api-mobile
- docs: completar documentación FASE 3
- fix: resolver 4 comentarios de Copilot
- fix: ajustar threshold de coverage a 0% temporalmente (sin tests)
- fix: corregir branches en workflows (develop → dev)


---

## [0.4.2] - 2025-11-19

### Tipo de Release: patch

- Actualización de dev (#20)
- chore: actualizar a edugo-infrastructure mongodb@v0.9.0 (#19)

---

## [0.4.1] - 2025-11-18

### Tipo de Release: patch

- fix: actualizar edugo-shared/bootstrap a v0.9.0 (#18)

---

## [0.3.0] - 2025-11-18

### Tipo de Release: minor

- chore: sync dev to main - Sprint 01 release
- chore: sync dev to main - testing v0.6.2 migration (#14)

---

## [0.2.0] - 2025-11-13

### Tipo de Release: minor

- release: v0.2.0 - Go 1.24.10 estandarizado (#12)

---

## [0.1.2] - 2025-11-12

### Tipo de Release: patch

- chore: actualizar shared a v0.4.0 + migración completada (#10)
- fix: verificar commits en sync-main-to-dev
- docs: documentar GitHub App y actualizar a v2.1.4
- feat: implementar GitHub App Token para sincronización automática

---

## [Unreleased]

### Changed
- **Integración con edugo-infrastructure v0.8.0** (2025-11-18)
  - Actualizar mongodb a v0.6.0 (usa migraciones de infrastructure)
  - Actualizar postgres a v0.8.0
  - Eliminar scripts locales redundantes (ahora en infrastructure)
  - Collections MongoDB ahora provistas por infrastructure:
    - material_summary
    - material_assessment_worker
    - material_event

### Added
- **Sprint-01 Fase 2 - MongoDB Schema & Repositories** (2025-11-18)
  - Schemas MongoDB para material_summary, material_assessment y material_event
  - Scripts de inicialización: init_collections.js (651 líneas)
  - Scripts de datos de prueba: seed_data.js (753 líneas)
  - Documentación completa: MONGODB_SCHEMA.md (1539 líneas)
  - Auditoría del código: AUDITORIA_RESULTADOS.md (1660 líneas)
  - Entidades de dominio MongoDB:
    - MaterialSummary con validación y versionado
    - MaterialAssessment con preguntas y opciones
    - MaterialEvent para auditoría con TTL
  - Repositories MongoDB implementados:
    - MaterialSummaryRepository (CRUD completo + queries por idioma)
    - MaterialAssessmentRepository (CRUD + agregaciones)
    - MaterialEventRepository (auditoría + estadísticas)
  - Tests de integración con testcontainers (9 tests, 100% passing)
  - Collections MongoDB creadas con índices optimizados
  - TTL index en material_event (90 días de retención)

## [0.1.1] - 2025-11-03

### Tipo de Release: patch

- fix: corregir workflow sync-main-to-dev (#5)
- Dev (#4)

---

## [0.1.0] - 2025-11-01

### Added
- Sistema GitFlow profesional implementado
- Workflows de CI/CD automatizados:
  - CI Pipeline con tests y validaciones
  - Tests con cobertura y servicios de infraestructura
  - Manual Release workflow (TODO-EN-UNO) para control total de releases
  - Docker only workflow para builds manuales
  - Release automático con versionado semántico
- GitHub Copilot custom instructions en español (adaptado para workers)
- Migración a edugo-shared con arquitectura modular
- Submódulos: common, logger, database/postgres
- .gitignore completo para Go
- Documentación completa de workflows
- Patrones específicos de workers (processors, retry logic)

### Changed
- Actualizado a Go 1.25.0
- Versionado corregido a v0.x.x (proyecto en desarrollo)
- Eliminado auto-version.yml (reemplazado por manual-release.yml)
- Adaptaciones específicas para workers (sin HTTP handlers)

### Fixed
- Corrección de errores de linter (errcheck)
- Permisos de GitHub Container Registry configurados

[Unreleased]: https://github.com/EduGoGroup/edugo-worker/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/EduGoGroup/edugo-worker/releases/tag/v0.1.0
