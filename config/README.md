# Configuración por Ambientes - Worker

## Archivos

- `config.yaml` - Configuración base (común a todos los ambientes)
- `config-local.yaml` - Desarrollo local
- `config-dev.yaml` - Servidor de desarrollo
- `config-qa.yaml` - QA/Staging
- `config-prod.yaml` - Producción
- `policy-local.json` - Política de inferencia para `APP_ENV=local` (mezclada sobre `internal/policy/default.json`)
- `policy-cloud.json` - Política de inferencia para `APP_ENV=cloud` (mezclada sobre `internal/policy/default.json`)

## Cómo Funciona

La aplicación carga configuración con esta precedencia (mayor a menor):

1. **Variables de ambiente** (ej: `EDUGO_WORKER_SERVER_PORT=9090`)
2. **Archivo específico** (ej: `config-dev.yaml`)
3. **Archivo base** (`config.yaml`)
4. **Defaults** (valores por defecto en código)

## Uso

### Cambiar Ambiente

```bash
# Local (default)
go run cmd/main.go

# Development
APP_ENV=dev go run cmd/main.go

# QA
APP_ENV=qa go run cmd/main.go

# Production
APP_ENV=prod go run cmd/main.go
```

### Sobrescribir con ENV Variables

```bash
# Cambiar puerto
APP_ENV=dev EDUGO_WORKER_SERVER_PORT=9090 go run cmd/main.go

# Cambiar log level
EDUGO_WORKER_LOGGING_LEVEL=debug go run cmd/main.go
```

## Variables de Ambiente

Prefijo: `EDUGO_WORKER_`

Formato: Reemplazar `.` con `_` y convertir a MAYÚSCULAS

Ejemplos:
- `server.port` → `EDUGO_WORKER_SERVER_PORT`
- `database.postgres.host` → `EDUGO_WORKER_DATABASE_POSTGRES_HOST`
- `logging.level` → `EDUGO_WORKER_LOGGING_LEVEL`

## Hosts Ollama y tope de inferencias simultáneas (HU-IA.10, AR-WORKER.5)

Los hosts de Ollama viven en `llm.hosts.<host>` (`local` por defecto, más cualquier host adicional como `gpu` vía YAML o `EDUGO_WORKER_LLM_HOSTS_<HOST>_*`) junto a la temperatura global `llm.temperature` (`0`, greedy determinista). El modelo de cada flujo no se configura aquí: vive en los ejecutores de la política (`internal/policy/default.json` y `config/policy-<ambiente>.json`).

Cada host declara:

| Clave | Variable (`local` / `<HOST>`) | Por defecto | Qué fija |
|---|---|---|---|
| `llm.hosts.<host>.base_url` | `LLM_LOCAL_BASE_URL` / `EDUGO_WORKER_LLM_HOSTS_<HOST>_BASE_URL` | `http://localhost:11434` | URL base de Ollama (única por host tras normalizar `/` final; `ErrInvalidLLMHost` si se repite o el nombre no cumple `^[a-z][a-z0-9_]{0,19}$` ni `"api"`) |
| `llm.hosts.<host>.max_in_flight` | `LLM_LOCAL_MAX_IN_FLIGHT` / `EDUGO_WORKER_LLM_HOSTS_<HOST>_MAX_IN_FLIGHT` | `1` | Generación y embeddings contra ese host Ollama |
| `llm.hosts.<host>.keep_alive` | `LLM_LOCAL_KEEP_ALIVE` / `EDUGO_WORKER_LLM_HOSTS_<HOST>_KEEP_ALIVE` | `30m` | Cuánto guarda Ollama el modelo tras cada petición |
| `llm.hosts.<host>.timeout` | `EDUGO_WORKER_LLM_HOSTS_<HOST>_TIMEOUT` | `120s` | Timeout HTTP por llamada de generación |
| `llm.hosts.<host>.embed_timeout` | `EDUGO_WORKER_LLM_HOSTS_<HOST>_EMBED_TIMEOUT` | `60s` | Timeout HTTP por llamada a `/api/embed` |
| `llm.api.max_in_flight` | `LLM_API_MAX_IN_FLIGHT` | `4` | Peticiones al proveedor de pago |

- **Regla D5 — Un host de Ollama es de un solo worker**: cada host en `llm.hosts.<host>` administra su propio tope `max_in_flight` y su propia sonda dentro del proceso; dos instancias del worker no comparten el limitador, y dos nombres de host dentro de un mismo worker no pueden compartir la misma URL.
- `0` o ausente es el valor por defecto; un valor negativo en `max_in_flight` no arranca (`ErrInvalidInferenceCap`), y un `timeout` o `embed_timeout` negativo tampoco (`ErrInvalidLLMHost`).
- El 1 local es lo medido como sano con `OLLAMA_NUM_PARALLEL=1`. Si se sube ese valor en Ollama, se sube este con él; el código no cambia.
- `prefetch_count` no cambia: el tope ya impide saturar el modelo.
- La espera de cada turno sale en el log (`turno de inferencia tomado`, con `wait_ms`) y en el histograma `worker_inference_wait_seconds`, con la etiqueta `limiter` (el nombre del host o `api`).

## `keep_alive` y calentamiento al arrancar (AR-MINT.3, AR-WORKER.5)

- Toda petición del worker a Ollama (`/api/generate` y `/api/embed`) lleva `keep_alive` con unidad (`"30m0s"`), y ese valor **manda sobre el `OLLAMA_KEEP_ALIVE` del servidor**. Uno solo por host para el generador y los embeddings.
- `0` o ausente es el valor por defecto (`config.DefaultLocalKeepAlive`): el worker nunca manda 0, que descargaría el modelo. Un negativo (`-1m`) es «para siempre», y la línea de arranque lo dice. Un valor sin unidad (`-1`) no arranca: el cargador no lo lee como duración.
- El calentamiento al arrancar ya no es una bandera global del YAML: se configura por host en la política (`hosts.<host>.warmup` en `config/policy-<ambiente>.json`) nombrando el ejecutor a calentar (por ejemplo `"gen_main"`, o `null` para desactivarlo). Con el calentamiento encendido, el worker pide a Ollama que cargue ese modelo en segundo plano y con su turno del tope del host: las primeras llamadas esperan la carga en la fila, fuera de su reloj de `timeout`. Un intento; si falla sigue arrancando sin morir.

## Política de inferencia, sonda de Ollama y re-suscripción de carriles (AR-MINT.4, AR-WORKER.3)

La política de inferencia se carga al arrancar desde el JSON embebido (`internal/policy/default.json`) más el
overlay opcional `config/policy-<APP_ENV>.json` (validado con `policy.ErrInvalidPolicy`; el worker y el arnés
`cmd/llm-harness -policy-env` usan el mismo cargador y no arrancan si es inválida o si un `timeout` de paso supera
el techo del cliente). En ella viven los hosts (`hosts.<host>.probe`, `warmup`, `turn_wait_max`,
`timeouts_to_service`), los ejecutores con sus topes de tokens de salida (`executors.<nombre>.output_cap_tokens`
y su referencia en `calibrated_by`) y la asignación por flujo (`flows.<flujo>.executors`).

Las antiguas claves `llm.local.health.*` y variables `LLM_LOCAL_HEALTH_*` desaparecen (AR-WORKER.3, D1); la sonda
se ajusta únicamente en `hosts.<host>.probe` de `config/policy-<ambiente>.json`:

| Clave (en política o YAML) | Variable | Por defecto | Qué fija |
|---|---|---|---|
| `hosts.local.probe.enabled` (`policy-*.json`) | — | `true` | Si se pausa la inferencia local cuando Ollama no responde |
| `hosts.local.probe.interval` (`policy-*.json`) | — | `5s` | Cada cuánto se sondea `GET /api/version` |
| `hosts.local.probe.timeout` (`policy-*.json`) | — | `3s` | Timeout por host en cada sonda (`>= 1s` y `< interval`) |
| `hosts.local.probe.failures_to_pause` (`policy-*.json`) | — | `2` | Fallos consecutivos para cerrar la puerta local |
| `messaging.rabbitmq.resubscribe.initial_delay` | `RABBITMQ_RESUBSCRIBE_INITIAL_DELAY` | `1s` | Espera inicial para re-suscribir un carril tras cierre de canal |
| `messaging.rabbitmq.resubscribe.max_delay` | `RABBITMQ_RESUBSCRIBE_MAX_DELAY` | `30s` | Tope del backoff exponencial de re-suscripción |

- La sonda verifica la `base_url` de cada host declarado en `llm.hosts.<host>` según su bloque `hosts.<host>.probe`. No arranca con duraciones menores de `1s`, `timeout >= interval`, `failures_to_pause < 1` o
  `max_delay < initial_delay` (`ErrInvalidPolicy` / `ErrInvalidResubscribe`).
- En entornos sin Ollama (solo modo `api`), `"probe": { "enabled": false }` en `config/policy-<ambiente>.json`
  deja la puerta desactivada.
- Indicadores Prometheus: `worker_local_inference_paused{host}` (`1` pausado, `0` abierto) y
  `worker_lane_subscribed{lane}` (`review`, `prep`, `material`).
- Líneas de log estables: `✅ Política de inferencia cargada` (`policy_version`, `policy_env`, `policy_file`, `policy_digest`),
  `inferencia local pausada: Ollama no responde`, `inferencia local reanudada: Ollama responde`,
  `suscripción de carril perdida; se volverá a suscribir`, `suscripción de carril restablecida`,
  `barrido del rescate omitido: inferencia local pausada`.

## Rescate de lo fallado en el carril de IA (HU-IA.6)

El worker es el reloj del rescate (ADR 0050): cada `sweep_interval` llama a
`POST /api/v1/internal/ai-failures/sweep` de learning con estos números, y learning, dueña de la tabla
`assessment.ai_failure`, decide qué republicar. Además, cuando un mensaje de revisión o de preparación va
a morir, el worker lo avisa (`POST /api/v1/internal/ai-failures/report`): un evento ilegible es de
clase `data`; cualquier otro error, de clase `service` (la cola no reintenta: todo error es el último). Con la IA apagada avisa «no
aplica». Token propio, scope `ai_failures.rescue`.

| Clave | Variable | Por defecto | Qué fija |
|---|---|---|---|
| `ai_rescue.enabled` | `AI_RESCUE_ENABLED` | `true` | Si arranca el planificador (el aviso va siempre) |
| `ai_rescue.sweep_interval` | `AI_RESCUE_SWEEP_INTERVAL` | `5m` | Cada cuánto se pide el barrido |
| `ai_rescue.min_age` | `AI_RESCUE_MIN_AGE` | `15m` | Edad mínima de un huérfano; debe superar los 10 minutos del candado |
| `ai_rescue.max_retries` | `AI_RESCUE_MAX_RETRIES` | `5` | Republicaciones antes de dejar la fila `failed` |
| `ai_rescue.retry_backoff` | `AI_RESCUE_RETRY_BACKOFF` | `2m,10m,30m,2h,6h` | La espera antes de cada republicación, separadas por comas |
| `ai_rescue.job_pending_stale_after` | `AI_RESCUE_JOB_PENDING_STALE_AFTER` | `6h` | Cuándo se da por colgado un job de PDF `pending` que nadie tomó |

- `0`, vacío o ausente es el valor por defecto. No arranca (`ErrInvalidAIRescue`) con una edad mínima de
  10 minutos o menos, un intervalo, un tope o una espera de menos de un segundo, o una lista de esperas
  con un hueco o un valor ilegible.
- Los números viajan en cada barrido: learning no guarda copia.
- Cada barrido deja la línea `barrido del rescate hecho` con `resolved`, `exhausted`, `republished`,
  `orphans` y `jobs_failed`; uno que falla deja `barrido del rescate falló, se reintenta en el próximo
  tic` y el reloj sigue.
- Para ver el rescate en minutos (el guion R12): `AI_RESCUE_SWEEP_INTERVAL=10s` y
  `AI_RESCUE_RETRY_BACKOFF=15s,15s,15s,15s,15s`. La edad mínima no se puede acortar por debajo del
  candado.

## Carril material→evaluación (`material_pipeline`, AR-PDF.1)

Los quince valores del carril están escritos en `config.yaml` y son los que usa el worker y con los que mide el
arnés (`cmd/llm-harness`, modos `material` y `material-pairs`): los dos leen la misma sección con la misma carga
(fichero, capa del ambiente y entorno). El código guarda los mismos valores como red y un test comprueba que
coinciden con el fichero; `internal/chunking` no tiene números propios.

| Clave | Variable | En `config.yaml` | Qué fija |
|---|---|---|---|
| `material_pipeline.download_max_bytes` | `MATERIAL_PIPELINE_DOWNLOAD_MAX_BYTES` | `104857600` (100 MB) | Único tope de tamaño del PDF: lo usan la descarga y el extractor |
| `material_pipeline.chunk_target_words` | `MATERIAL_PIPELINE_CHUNK_TARGET_WORDS` | `300` | Palabras que busca cada trozo; el único número del troceo que se toca |
| `material_pipeline.chunk_max_percent` | `MATERIAL_PIPELINE_CHUNK_MAX_PERCENT` | `133.33` | Tope duro del trozo, en % del objetivo (300 → 400) |
| `material_pipeline.chunk_min_percent` | `MATERIAL_PIPELINE_CHUNK_MIN_PERCENT` | `66.67` | Mínimo antes de que un encabezado corte, en % (300 → 200) |
| `material_pipeline.chunk_merge_percent` | `MATERIAL_PIPELINE_CHUNK_MERGE_PERCENT` | `26.67` | Un resto final por debajo se fusiona con el trozo anterior, en % (300 → 80) |
| `material_pipeline.chunk_max_words` | `MATERIAL_PIPELINE_CHUNK_MAX_WORDS` | no se escribe | Fija el máximo a mano; con un valor > 0 gana a su porcentaje |
| `material_pipeline.chunk_min_words` | `MATERIAL_PIPELINE_CHUNK_MIN_WORDS` | no se escribe | Fija el mínimo a mano; gana a su porcentaje |
| `material_pipeline.chunk_merge_threshold_words` | `MATERIAL_PIPELINE_CHUNK_MERGE_THRESHOLD_WORDS` | no se escribe | Fija la fusión a mano; gana a su porcentaje |
| `material_pipeline.dedupe_high` | `MATERIAL_PIPELINE_DEDUPE_HIGH` | `0.93` | Coseno desde el que dos candidatas son duplicadas sin preguntar al modelo |
| `material_pipeline.dedupe_low` | `MATERIAL_PIPELINE_DEDUPE_LOW` | `0.50` | Coseno bajo el que son distintas sin preguntar; entre los dos juzga el modelo |
| `material_pipeline.relevance_min` | `MATERIAL_PIPELINE_RELEVANCE_MIN` | `0.4` | Puntuación de relevancia (0..1) bajo la que una candidata se descarta |
| `material_pipeline.relevance_mode` | `MATERIAL_PIPELINE_RELEVANCE_MODE` | `local` | Proveedor del paso de relevancia: `local` o `api` |
| `material_pipeline.verbatim_max_words` | `MATERIAL_PIPELINE_VERBATIM_MAX_WORDS` | `25` | Una candidata que copia más palabras seguidas de su trozo no sale por API |
| `material_pipeline.relevance_max_ideas` | `MATERIAL_PIPELINE_RELEVANCE_MAX_IDEAS` | `50` | Ideas del agregado del job que ve cada juicio de relevancia |
| `material_pipeline.target_questions_default` | `MATERIAL_PIPELINE_TARGET_QUESTIONS_DEFAULT` | `20` | Preguntas del borrador cuando el job no trae `target_questions` |
| `material_pipeline.images_enabled` | `MATERIAL_PIPELINE_IMAGES_ENABLED` | `false` | Interruptor de las imágenes de cada página (AR-PDF.4); apagado no se ejecuta ningún programa |
| `material_pipeline.images_render_dpi` | `MATERIAL_PIPELINE_IMAGES_RENDER_DPI` | `100` | Resolución de la página renderizada, de 50 a 300 |
| `material_pipeline.images_page_timeout` | `MATERIAL_PIPELINE_IMAGES_PAGE_TIMEOUT` | `10s` | Tope de tiempo por página, de 1 s a 2 min; pasado, la página queda sin imágenes |

- Los tres porcentajes se aplican sobre `chunk_target_words` y se redondean al entero más cercano: al subir el
  objetivo, el máximo, el mínimo y la fusión lo siguen.
- **Cambiar los números del troceo pide repetir la medida** (ADR 0048 del ecosistema): los topes de salida de la
  política, el tope de 120 s por llamada y las corridas ya hechas están medidos con trozos de 300.
- `0` o ausente es el valor por defecto. Una sección incoherente **no arranca** (`ErrInvalidMaterialPipeline`),
  con un mensaje que nombra la clave y su variable: un valor negativo, un mínimo mayor que el objetivo, un
  objetivo mayor que el máximo, una fusión mayor que el mínimo, `dedupe_low` mayor que `dedupe_high`, un umbral
  fuera de 0..1, un `relevance_mode` que no sea `local` ni `api`, o una resolución o un tope de las imágenes
  fuera de su rango (se validan también con el interruptor apagado).
- **Las imágenes de cada página** (AR-PDF.4): encendidas, el extractor renderiza cada página del rango con
  `pdftoppm` y saca sus imágenes incrustadas con `pdfimages` (Poppler), las mide (ancho, alto y peso), las borra
  antes de pasar a la siguiente y escribe una línea por documento, `imágenes por página
  (página:renderizadas+incrustadas)`, con `per_page` (por ejemplo `1:1+1 2:1+0`). `HasImages` del resultado es
  `true` si alguna página tiene una incrustada. Nada de esto llega al modelo: el texto, las páginas y los trozos
  salen idénticos. Una página en la que la herramienta falla o se pasa del tope queda sin imágenes, con un aviso,
  y la extracción sigue. **Encendido sin Poppler, el worker no arranca**: el error nombra el programa que falta y
  la clave. El `Dockerfile` no instala Poppler: el interruptor queda apagado mientras no se despliegue.
- El arnés no mide sin `config/config.yaml`: si no lo encuentra (busca en `./config` y `../config`), falla y
  dice dónde buscó. Se corre desde la raíz del repo (`make llm-harness`).

## Secretos

**NUNCA** commitear secretos en archivos YAML.

Usar variables de ambiente:
- `RABBITMQ_URL` - URL completa de RabbitMQ
- `SERVICE_JWT_SECRET` - secreto del JWT de servicio (M2M)
- `LLM_API_KEY` - clave del proveedor por API

El worker no tiene base de datos: no usa `POSTGRES_*` ni `MONGODB_*`.

## Agregar Nueva Configuración

1. Agregar campo en `internal/config/config.go`
2. Agregar valor en `config.yaml` (base)
3. Sobrescribir en archivos específicos si es necesario
4. Usar en código: `cfg.NuevoCampo`
