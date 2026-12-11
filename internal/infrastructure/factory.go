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

// CreatePDFExtractor crea un extractor de PDF según configuración: su tope de tamaño
// es el de la descarga (material_pipeline.download_max_bytes), el único que hay.
//
// The page images (material_pipeline.images_*, AR-PDF.4) are passed as an option. On
// without pdftoppm or pdfimages, the error names the program and the key, and the
// worker does not start (WithInfrastructure turns it into the builder's error).
func (f *Factory) CreatePDFExtractor() (pdf.Extractor, error) {
	f.logger.Info("creando extractor PDF")
	mp := f.config.GetMaterialPipelineConfigWithDefaults()
	return pdf.NewExtractor(f.logger, mp.DownloadMaxBytes, pdf.WithImages(pdf.ImageSettings{
		Enabled:     mp.ImagesEnabled,
		RenderDPI:   mp.ImagesRenderDPI,
		PageTimeout: mp.ImagesPageTimeout,
	}))
}
