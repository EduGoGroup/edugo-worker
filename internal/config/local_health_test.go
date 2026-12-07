package config

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// TestLocalHealthConfig_Defaults verifica los valores por defecto de la sonda de Ollama
// tanto desde código como desde config.yaml vía Load().
func TestLocalHealthConfig_Defaults(t *testing.T) {
	want := LocalHealthSettings{
		Enabled:         true,
		Interval:        5 * time.Second,
		Timeout:         3 * time.Second,
		FailuresToPause: 2,
	}
	got, err := LocalHealthConfig{}.Settings()
	if err != nil {
		t.Fatalf("el bloque vacío usa los valores por defecto: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("por defecto: got %+v, want %+v", got, want)
	}

	got, err = (LocalHealthConfig{Interval: 0, Timeout: 0, FailuresToPause: 0}).Settings()
	if err != nil {
		t.Fatalf("el cero explícito usa los valores por defecto: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ceros explícitos: got %+v, want %+v", got, want)
	}

	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load sin variables: %v", err)
	}
	if got, err = cfg.LLM.Local.Health.Settings(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("config.yaml: got %+v (%v), want %+v", got, err, want)
	}

	t.Setenv("LLM_LOCAL_HEALTH_INTERVAL", "0s")
	t.Setenv("LLM_LOCAL_HEALTH_TIMEOUT", "0s")
	t.Setenv("LLM_LOCAL_HEALTH_FAILURES_TO_PAUSE", "0")
	if cfg, err = Load(); err != nil {
		t.Fatalf("Load con ceros: %v", err)
	}
	if got, err = cfg.LLM.Local.Health.Settings(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ceros por variable: got %+v (%v), want %+v", got, err, want)
	}
}

// TestLocalHealthConfig_Env verifica la lectura de las variables LLM_LOCAL_HEALTH_*
// mediante el loader real y el rechazo al arrancar con valores inválidos.
func TestLocalHealthConfig_Env(t *testing.T) {
	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")

	t.Setenv("LLM_LOCAL_HEALTH_ENABLED", "false")
	t.Setenv("LLM_LOCAL_HEALTH_INTERVAL", "10s")
	t.Setenv("LLM_LOCAL_HEALTH_TIMEOUT", "4s")
	t.Setenv("LLM_LOCAL_HEALTH_FAILURES_TO_PAUSE", "5")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load con variables: %v", err)
	}
	want := LocalHealthSettings{
		Enabled:         false,
		Interval:        10 * time.Second,
		Timeout:         4 * time.Second,
		FailuresToPause: 5,
	}
	got, err := cfg.LLM.Local.Health.Settings()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("por variable: got %+v (%v), want %+v", got, err, want)
	}

	t.Setenv("LLM_LOCAL_HEALTH_TIMEOUT", "10s")
	if _, err = Load(); !errors.Is(err, ErrInvalidLocalHealth) {
		t.Fatalf("un timeout >= interval no debe arrancar: %v", err)
	}
}

// TestLocalHealthConfig_RejectsInvalid comprueba que toda configuración inválida de
// salud local devuelve un error tipado ErrInvalidLocalHealth.
func TestLocalHealthConfig_RejectsInvalid(t *testing.T) {
	for name, cfg := range map[string]LocalHealthConfig{
		"intervalo menor a 1s":      {Interval: 500 * time.Millisecond},
		"intervalo negativo":        {Interval: -time.Second},
		"timeout negativo":          {Timeout: -time.Second},
		"timeout igual al default":  {Timeout: 5 * time.Second},
		"timeout mayor al interval": {Interval: 2 * time.Second, Timeout: 4 * time.Second},
		"timeout igual al interval": {Interval: 4 * time.Second, Timeout: 4 * time.Second},
		"umbral negativo":           {FailuresToPause: -1},
	} {
		if _, err := cfg.Settings(); !errors.Is(err, ErrInvalidLocalHealth) {
			t.Fatalf("%s: se esperaba ErrInvalidLocalHealth, llegó %v", name, err)
		}
	}

	if _, err := (LocalHealthConfig{
		Interval:        2 * time.Second,
		Timeout:         time.Second,
		FailuresToPause: 1,
	}).Settings(); err != nil {
		t.Fatalf("configuración mínima válida rechazada: %v", err)
	}
}
