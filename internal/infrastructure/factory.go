package infrastructure

import (
	"github.com/EduGoGroup/edugo-shared/logger"
	"github.com/EduGoGroup/edugo-worker/internal/config"
	"github.com/EduGoGroup/edugo-worker/internal/infrastructure/pdf"
)

// Factory crea instancias de servicios de infraestructura
// Centraliza la creación del extractor de PDF.
type Factory struct {
	config config.Config
	logger logger.Logger
}

// NewFactory crea una nueva factory de servicios
func NewFactory(cfg config.Config, logger logger.Logger) *Factory {
	return &Factory{
		config: cfg,
		logger: logger,
	}
}

// CreatePDFExtractor crea un extractor de PDF según configuración
func (f *Factory) CreatePDFExtractor() (pdf.Extractor, error) {
	f.logger.Info("creando extractor PDF")
	return pdf.NewExtractor(f.logger), nil
}
