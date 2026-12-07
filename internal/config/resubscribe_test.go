package config

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// TestResubscribeConfig_Defaults verifica los valores por defecto de re-suscripción
// tanto desde código como desde config.yaml vía Load().
func TestResubscribeConfig_Defaults(t *testing.T) {
	want := ResubscribeSettings{
		InitialDelay: time.Second,
		MaxDelay:     30 * time.Second,
	}
	got, err := ResubscribeConfig{}.Settings()
	if err != nil {
		t.Fatalf("el bloque vacío usa los valores por defecto: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("por defecto: got %+v, want %+v", got, want)
	}

	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load sin variables: %v", err)
	}
	if got, err = cfg.Messaging.RabbitMQ.Resubscribe.Settings(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("config.yaml: got %+v (%v), want %+v", got, err, want)
	}
}

// TestResubscribeConfig_Env verifica la lectura de RABBITMQ_RESUBSCRIBE_* mediante el
// loader real y el rechazo cuando max_delay es menor que initial_delay.
func TestResubscribeConfig_Env(t *testing.T) {
	t.Chdir("../..")
	t.Setenv("APP_ENV", "local")
	t.Setenv("RABBITMQ_URL", "amqp://test")

	t.Setenv("RABBITMQ_RESUBSCRIBE_INITIAL_DELAY", "2s")
	t.Setenv("RABBITMQ_RESUBSCRIBE_MAX_DELAY", "1m")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load con variables: %v", err)
	}
	want := ResubscribeSettings{
		InitialDelay: 2 * time.Second,
		MaxDelay:     time.Minute,
	}
	got, err := cfg.Messaging.RabbitMQ.Resubscribe.Settings()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("por variable: got %+v (%v), want %+v", got, err, want)
	}

	t.Setenv("RABBITMQ_RESUBSCRIBE_MAX_DELAY", "500ms")
	if _, err = Load(); !errors.Is(err, ErrInvalidResubscribe) {
		t.Fatalf("un max_delay < initial_delay no debe arrancar: %v", err)
	}
}

// TestResubscribeConfig_RejectsInvalid comprueba que toda configuración inválida de
// re-suscripción devuelve un error tipado ErrInvalidResubscribe.
func TestResubscribeConfig_RejectsInvalid(t *testing.T) {
	for name, cfg := range map[string]ResubscribeConfig{
		"initial_delay negativo":          {InitialDelay: -time.Second},
		"max_delay negativo":              {MaxDelay: -time.Second},
		"max_delay menor a initial_delay": {InitialDelay: 10 * time.Second, MaxDelay: 5 * time.Second},
		"initial_delay mayor al default":  {InitialDelay: 40 * time.Second},
	} {
		if _, err := cfg.Settings(); !errors.Is(err, ErrInvalidResubscribe) {
			t.Fatalf("%s: se esperaba ErrInvalidResubscribe, llegó %v", name, err)
		}
	}

	if _, err := (ResubscribeConfig{
		InitialDelay: 5 * time.Second,
		MaxDelay:     5 * time.Second,
	}).Settings(); err != nil {
		t.Fatalf("max_delay igual a initial_delay debe ser válido: %v", err)
	}
}
