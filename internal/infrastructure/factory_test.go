package infrastructure

import (
	"io"
	"log/slog"
	"testing"

	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createTestLogger crea un logger silencioso para tests
func createTestLogger() logger.Logger {
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return logger.NewSlogAdapter(discardLogger)
}

func TestFactory_CreatePDFExtractor(t *testing.T) {
	// Arrange
	cfg := config.Config{
		// No requiere configuración específica para PDF
	}
	logger := createTestLogger()
	factory := NewFactory(cfg, logger)

	// Act
	extractor, err := factory.CreatePDFExtractor()

	// Assert
	require.NoError(t, err, "no debería haber error al crear extractor PDF")
	assert.NotNil(t, extractor, "el extractor PDF no debería ser nil")
}
