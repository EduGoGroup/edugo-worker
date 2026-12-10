# scripts/e2e — los guiones de inyección de punta a punta

Guiones en Python 3 (solo biblioteca estándar) que inyectan casos reales contra **el entorno local**
y dejan un JSON por caso. Nacieron en la corrida del 2026-11-24 (ecosistema,
`documentacion/analisis/inferencia-e2e/`, que queda congelada como evidencia) y viven aquí desde la AR-IA.2.

| Guion | Casos |
|---|---|
| `revision/run.py` | P1 a P3 y P3n (preparación), R1 a R11, R7n, R12b, R13 y R14n (revisión) |
| `material/run.py` | M1 a M8 (material → evaluación; M6–M8 delegan en `engine_cases.py`) |
| `material/engine_cases.py` | M6, M8, M7, M2 y M3 sobre el doble HTTP `ollama_double.py` (sin modelo real) |
| `concurrency/run.py` | C1 (el tope de inferencias: tres revisiones y dos PDF cortos a la vez) |
| `pause/run.py` | PZ1 y PZ2 (puerta ante Ollama caído y reanudación), PZ3 (re-suscripción tras cierre de conexión) |

`e2e_env.py` es lo único que comparten: la guarda, las rutas de lo que vive fuera del repo, `--out-dir` y
la regla del código de salida. Los ayudantes de HTTP, SQL y RabbitMQ siguen duplicados entre los dos
guiones (deuda apuntada en el ecosistema).

## Uso

Desde la raíz del worker:

```bash
python3 scripts/e2e/revision/run.py --list
python3 scripts/e2e/material/run.py --list
```

```bash
EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/revision/run.py --cases R5,R8 --out-dir <carpeta>
```

```bash
EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/revision/run.py --no-model --out-dir <carpeta>
```

```bash
EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/material/run.py --no-model --out-dir <carpeta>
```

- `--list` no necesita entorno ni pasa por la guarda: lista cada caso con su marca.
- `--cases` o `--no-model`, uno de los dos. `--no-model` corre solo los casos marcados «sin modelo».
- `--out-dir` es **obligatorio** para correr. Dentro se crea **una carpeta por corrida** con la fecha en UTC
  (`20261125T120000Z`): nada se pisa. Se rechaza una ruta dentro de
  `documentacion/analisis/inferencia-e2e/`.
- Material: M4 lee el `M1.json` de su misma corrida (`--cases M1,M4`) o recibe `--assessment-id`. M1 sube
  `ciclo_del_agua.pdf` salvo que se le dé `--material-id`. Además: `--pdf`, `--answers-file`,
  `--timeout-min`.
- Motor de flujo (`material/engine_cases.py` + `material/ollama_double.py`): levanta un servidor HTTP
  determinista en `127.0.0.1:0` y reinicia el worker con `LLM_LOCAL_BASE_URL` apuntando al doble y
  `AI_RESCUE_ENABLED=true` (`AI_RESCUE_SWEEP_INTERVAL=3s`, `AI_RESCUE_RETRY_BACKOFF=3s,3s,3s,3s,3s`),
  restaurando el worker por defecto en `finally`. Además de `M6`, `M8` y `M7`, `engine_cases.py` también
  corre `M2` y `M3` (todos con `needs_model=False` sobre el doble):
  - `python3 scripts/e2e/material/engine_cases.py --list`
  - `EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/material/engine_cases.py --cases M6,M8,M7,M2,M3 --out-dir <carpeta>`
  - `M6`: bucle de repetición en los 5 tipos de un trozo (10 llamadas `propose_*`, 0 `verify_candidate`,
    `done`, `outcome=degraded`, `chunks_degraded=1`, `reason_code=no_candidates_quality`).
  - `M8`: bucle de repetición en 1 tipo (`multiple_select`, 6 llamadas `propose_*` en el trozo, `done`,
    `outcome=degraded`, `chunks_degraded=1`, `reason_code=no_multiple_select_quality`).
  - `M7`: caída de socket en la llamada `k=2` de `score_relevance` → aparca con `waiting_on=service`,
    `reason_code=score_relevance_service`, `k-1` scores persistidos y cola vacía; tras `bring_up()`, el
    barrido reanuda con 0 llamadas a `digest`/`propose`/`verify`/`embed`/`judge`, tantas llamadas
    `score_relevance` respondidas como candidatas vivas (`candidate`, `score` nulo) quedaban al aparcar, y
    entrega `done`.
  - `M2`: reanudación tras `SIGKILL` en fase 1 contra el doble con demora (`0.5s`); si no se acierta la
    ventana de fase 1 el caso se marca `not_tested` y falla con salida distinta de 0 (nunca falso verde). La
    cuenta de `Mensaje enviado a la cola muerta` (la cola no reintenta: del transporte solo queda esa línea; el handler
    escribe además `Error procesando evento`; M6, M8, M7, M2 y M3 afirman que no hay ninguna) lee el log del arranque
    anterior hasta el `SIGKILL` y el del arranque nuevo entero.
  - `M3`: escuela con pipeline apagado (`failed` en fase 0 sin pasar por `processing`, y segundo disparo `202`).
  - El doble clasifica aparte la preparación (`prepare_question`) y la revisión (`review_answer`): la
    preparación de las `short_answer` y `open_ended` que learning encola al recibir el borrador llega al
    doble, y no cuenta como llamada prohibida en `M7`. Qué hace falta antes de correrlo, en
    «Antes de correr `engine_cases.py`».
- Un caso cada vez, en serie: hay un solo entorno.

## El caso de concurrencia (C1)

```bash
EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/concurrency/run.py --out-dir <carpeta>
```

`C1` es **con modelo**: se mide, no es gate, y arranca Ollama (se pregunta antes de correrlo). Siembra en
serie tres exámenes con la preparación fijada a mano y guarda un intento de cada uno; con el worker parado,
entrega los tres intentos y pide la generación de dos `ciclo_del_agua.pdf`; después arranca el worker, que
recibe los cinco mensajes de golpe. Reusa los ayudantes de `revision/` y de `material/` sin cambiarlos
(importa `material/run.py` con otro nombre de módulo; su `main` está tras `if __name__`).

- **Afirma solo relojes y colas**: ninguna línea `Client.Timeout exceeded` y ninguna `Mensaje enviado a la
  cola muerta` en el log del worker durante la ventana, y las tres colas muertas igual que antes. La cola es
  solo transporte (AR-WORKER.4): ya no existe la línea de reintento.
- **Anota sin afirmar** (`measured`): cuántas líneas `paso agotado` y `flujo aparcado` dejó el motor
  (`engine_lines`), el estado final de cada respuesta, intento y job, la espera de cada
  turno (`turn_waits`, de las líneas `turno de inferencia …`) y el reloj de pared, junto a los 1.023 s
  medidos sin tope con menos carga.
- `--timeout-min` cambia el tope de la ventana (40 minutos por defecto). `--list` no necesita entorno.
- Deja sembrado: tres evaluaciones con su intento, dos materiales y sus jobs.

## Los casos de pausa y re-suscripción (PZ1 a PZ3)

```bash
python3 scripts/e2e/pause/run.py --list
EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/pause/run.py --no-model --out-dir <carpeta>
EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/pause/run.py --cases PZ1,PZ2 --out-dir <carpeta>
```

- **`PZ1` y `PZ2` siempre corren juntos** (`--cases PZ1,PZ2`; pasar `PZ1` o `PZ2` solo falla con `rc=2`).
  El guion levanta un proxy HTTP en loopback (`LoopbackProxy`) delante del Ollama de trabajo
  (`EDUGO_PAUSE_UPSTREAM`, por defecto `EDUGO_OLLAMA_URL`) y reinicia el worker con `LLM_LOCAL_BASE_URL`
  apuntando al proxy; al terminar, devuelve el worker a su configuración anterior.
  - `PZ1` (`sin modelo` en sus afirmaciones): siembra dos intentos en escuela `local` con preparación fijada
    (`prep_mode="offline"`) y sube `ciclo_del_agua.pdf`, cierra el proxy antes de arrancar el worker, espera
    `inferencia local pausada: Ollama no responde`, entrega los dos intentos y pide el PDF, espera 90 s y
    afirma cero líneas `paso agotado` (con la puerta cerrada ningún paso corre), cero `Mensaje enviado a la cola muerta` y las tres
    colas muertas iguales que antes (anotando `unacked`).
  - `PZ2` (`modelo`, se pregunta antes de correr): abre el proxy, espera `inferencia local reanudada: Ollama responde`
    y que terminen los dos intentos y el job del PDF (`--timeout-min`, 20 min por defecto), afirma las tres
    colas muertas iguales y anota `time_to_resume_s` y los estados finales.
- **`PZ3`** (`sin modelo`, corre con `--no-model` o `--cases PZ3`): localiza en `/api/consumers` la conexión
  de RabbitMQ que sirve a `edugo-worker-material`, la cierra con `DELETE /api/connections/<nombre>`, espera en
  el log `suscripción de carril perdida; se volverá a suscribir` y `suscripción de carril restablecida` en
  menos de 60 s, afirma 1 consumidor nuevo en `edugo.material.assessment.requested` y las tres colas muertas
  iguales que antes.

## Qué necesita levantado

`make -C EduBack up-local` (Postgres `:5433` en esquema **`3.115.0`**, RabbitMQ, las API y el worker),
`edugo-minio` arriba para los casos de material que suben un PDF y la clave de las cuentas `@edugo.test` en
`EDUGO_BASE_PASSWORD`. `edugo-worker` corre **nativamente en la Mac** (no dentro de Docker), administrado
por `make -C EduBack _start-worker-local` / `_stop-worker`. El login pasa por identity-core, por internet.
Los casos con modelo piden además Ollama con el modelo de revisión y, en material, `embeddinggemma`.

Lo que vive fuera de este repo se busca en `EduBack/`, la carpeta madre del worker: su `Makefile` (targets
`_stop-worker`, `_start-worker-local`, `_stop-ollama`, `_ensure-ollama`) y el `.env.local` de
`edugo-api-learning` y `edugo-api-identity`. Si el worker está en otra parte (un worktree), se apunta con
`EDUGO_EDUBACK_DIR`; si falta algo, el mensaje nombra esa variable.

Otras variables, todas con su valor local por defecto: `EDUGO_IDENTITY_URL`, `EDUGO_LEARNING_URL`,
`EDUGO_ACADEMIC_URL`, `EDUGO_OLLAMA_URL`, `RABBIT_API`, `RABBIT_USER`, `RABBIT_PASS`,
`EDUGO_PG_CONTAINER`, `EDUGO_PG_USER`, `EDUGO_PG_DB`, `EDUGO_ANSWER_TIMEOUT`.

## Antes de correr `engine_cases.py`

Todo es en la Mac y contra la base local `edugo`. Cada paso se comprueba antes del siguiente. Las órdenes
`make -C EduBack…` se corren desde la raíz del ecosistema; la del guion, desde la raíz del worker.

1. **Ramas.** `edugo-api-learning` en `dev`, en `f4a3de2` o posterior (trae `chunks_degraded` en la ruta
   interna del job), y `edugo-infrastructure` en `dev` (esquema `3.115.0`, tag `postgres/v0.900.39`).
2. **Esquema `3.115.0` en local.** Se llega con
   `make -C EduBack/edugo-dev-environment/migrator docker-recreate`, que **borra la base local `edugo`** y la
   vuelve a sembrar con `system` + `base`: lo decide quien es dueño de la máquina, nadie lo corre por su
   cuenta. Se comprueba así:

   ```bash
   docker exec edugo-migrator-postgres psql -U edugo -d edugo -tA -c \
     "SELECT version FROM public.schema_version ORDER BY id DESC LIMIT 1"
   docker exec edugo-migrator-postgres psql -U edugo -d edugo -tA -c \
     "SELECT column_name FROM information_schema.columns
      WHERE table_schema = 'content' AND table_name = 'material_pipeline_job'
        AND column_name IN ('outcome','waiting_on','reason_code','resume_count','next_resume_at')
      ORDER BY column_name"
   ```

   La primera da `3.115.0`; la segunda, las cinco columnas.
3. **Docker.** El contexto activo es el de la Mac (`docker context show`), no `mint`: `sql()` hace
   `docker exec edugo-migrator-postgres`. Arriba `edugo-migrator-postgres` y `edugo-minio` (el pre-vuelo de
   `up-local` no los arranca) y `edugo-rabbitmq` (ese sí lo arranca si está parado), y después
   `make -C EduBack up-local` (escribe `local` en `/tmp/edugo-mode`, que pide la guarda).
4. **La base limpia, no solo las colas.** El guion corre el worker con el barrido de rescate a 3 s: un job
   aparcado o una fila viva de `assessment.ai_failure` de otra corrida se reanuda contra el doble y desplaza
   los índices de trozo y de embeddings que el doble asigna por orden de llegada. Lo seguro es partir de la
   base recién recreada del paso 2. Las colas de trabajo, vacías también.
5. **El PDF de `M2`** tiene que dar dos trozos o más: con uno solo la ventana de la fase 1 no existe y el caso
   sale `not_tested` con código 1. `--pdf` cambia el PDF de **todos** los casos de la corrida: si `M2` necesita
   otro, se corre aparte (`--cases M2 --pdf <ruta>`).
6. **La orden**, desde la raíz del worker, con la clave de las cuentas `@edugo.test` del seed `base`
   (`edugo-infrastructure/postgres/seeds/`) en `EDUGO_BASE_PASSWORD`; aquí no se escribe:

   ```bash
   EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/material/engine_cases.py --cases M6,M8,M7,M2,M3 --out-dir <carpeta>
   echo $?
   ```

   El código de salida se lee sin pipe (`0`, `1`, `2` o `3`, en «La marca y el código de salida»). Por cada
   caso el guion levanta el doble en `127.0.0.1:0`, para el worker y lo arranca con `make _start-worker-local`
   y las variables del doble (`LLM_LOCAL_BASE_URL`, `AI_RESCUE_*`), y al terminar para el doble y vuelve a
   arrancar el worker con su configuración por defecto. El worker no hereda `EDUGO_BASE_PASSWORD` ni
   `RABBIT_PASS`.

## La guarda de entorno local

Antes de la primera petición, el guion comprueba tres cosas, de solo lectura. Si falla una, sale con
`rc=3` sin haber llamado a nada con token:

1. Todas las URL que usa son de `localhost`, `127.0.0.1` o `::1`. Una URL de fuera no se llama nunca.
2. `/tmp/edugo-mode` dice `local` (lo escribe `make up-local`; `make down` lo borra).
3. El proceso que escucha en el puerto de identity, learning y academic tiene una conexión abierta al
   Postgres local (`lsof` sobre su PID, tras un `/health` sin token). Es la única que mira el proceso
   vivo: caza una API arrancada a mano contra Neon después de `up-local`.

Falla cerrado: lo que no se pudo leer cuenta como problema.

## La marca y el código de salida

Cada caso lleva `needs_model` (en `--list` y en su JSON). Sin modelo: P3n, R5, R7n, R8, R11, R13, R14n, M3, M6, M7, M8 (más M2 cuando corre en `engine_cases.py` sobre `OllamaDouble`), PZ1 y PZ3 (PZ1 solo corre emparejado con PZ2; `--no-model` en `pause/run.py` corre PZ3).
Solo esos pueden ser un gate (ADR 0048 del ecosistema: la salida de un modelo se mide, no se prueba).
`R14n` tarda algo más de 10 minutos: espera la edad mínima del barrido (610 s, justo por encima del candado de la
revisión) con el worker parado, y es lo que más pesa de la pasada sin modelo.

| `rc` | Qué significa |
|---|---|
| 0 | Todo lo afirmado por los casos sin modelo pasó |
| 1 | Un caso sin modelo tiene una afirmación en rojo o un error, o un caso cualquiera no pudo correr (rompió antes de sembrar nada, o falta algo de `EduBack/`) |
| 2 | Uso inválido |
| 3 | La guarda: no es el entorno local |

En un caso con modelo, las afirmaciones en rojo y las esperas agotadas se cuentan en la línea
`casos con modelo no cumplidos: n` y no suben el código.

## Las variantes sin modelo

Afirmaban la conducta con defecto; cada HU que arregló el suyo cambió el valor esperado en un solo sitio.
Hoy afirman la conducta corregida.

| Caso | Función común | Qué afirma hoy | La invirtió |
|---|---|---|---|
| P3n (y P3) | `case_p3n`, `case_p3` | El mensaje de una pregunta ya `ready` deja la línea `preparación ya lista, no se repite`, no llama al modelo y no cambia la fila; el 409 por hash viejo sigue | HU-IA.4 |
| R7n (y R7) | `direct_flow_review` | El candado queda liberado tras finalizar | HU-IA.1 |
| R13 | `case_r13` | A la cola muerta solo va lo ilegible. Los dos mensajes ilegibles (tipo desconocido y JSON roto) fallan una sola vez y mueren al momento: `x-retry-count=0`, `x-dead-reason=permanent`, `x-error` no vacío, persistentes y con una línea de cola muerta cada uno, sin campos de reintento. El tercero, una revisión legible de un intento que no existe, lo atiende el flujo y **no** llega a la cola muerta. Con la IA apagada, la sonda queda `none` | HU-IA.3, HU-IA.4 y AR-WORKER.4 |

Los dos casos que afirmaban los reintentos de la cola se borraron con la HU-WORKER.2: la revisión corre
sobre el motor, el transporte no reintenta (`MaxRetries=0`, fijo desde la AR-WORKER.4) y un fallo del modelo
ya no llega a la cola muerta. R12b, con modelo, se reescribió: para Ollama a mitad de un intento de varias
abiertas y afirma que el flujo aparca y avisa `service`, que no hay ninguna línea de cola muerta ni nada en
la cola muerta, y que el barrido republica y termina el intento sin reinyectar. Si lo que escucha en `:11434` es el Ollama de escritorio, lo mata: se corre con permiso. Un caso
sin modelo no arranca Ollama al restaurar el entorno.

## Qué deja sembrado

Nada se limpia: cada caso deja su evaluación, su intento y, según el caso, mensajes en colas muertas (R13) o dos jobs `failed` con su motivo, que no bloquean su material (M3). El único SQL que escribe es el de R7 y R7n
(`llm.review.flow`), que se restaura al terminar el caso.

## Gate

Sin red ni Docker, desde la raíz del worker:

```bash
python3 -m unittest discover -s scripts/e2e/tests -v
```

```bash
python3 -m py_compile scripts/e2e/e2e_env.py scripts/e2e/revision/*.py scripts/e2e/material/*.py scripts/e2e/concurrency/run.py scripts/e2e/pause/run.py scripts/e2e/tests/*.py
```
