# PDF de prueba de las imágenes de cada página (AR-PDF.4)

Tres PDF de una página, en español y con texto escrito a mano para esta prueba, que ejercitan las dos
herramientas de Poppler detrás de las imágenes de cada página: `pdftoppm` (la página renderizada) y
`pdfimages` (las imágenes incrustadas). Los usan `images_integration_test.go` (etiqueta `integration`) y la
medida de la ficha.

| PDF | Qué tiene | `pdfimages -list` | Palabras |
|---|---|---|---|
| con_foto.pdf | «Las nubes y la lluvia»: dos párrafos y una foto raster de 320×200 (JPEG RGB opaco, sin máscara) | 1 fila, tipo `image`, `jpeg` | 130 |
| tabla_y_formula.pdf | «La velocidad media»: la fórmula v = d/t y una tabla de cuatro columnas, **dibujadas** con texto y trazos vectoriales (bordes CSS), sin ninguna imagen raster | 0 filas | 118 |
| sin_imagenes.pdf | «Los volcanes»: dos párrafos de texto, nada más | 0 filas | 129 |

Con las dos herramientas, lo esperado es: en los tres, **una imagen renderizada por página**; en
`con_foto.pdf`, además, **una incrustada**; en los otros dos, ninguna. Los tres pasan el umbral del
«escaneado» del extractor (más de 50 palabras).

## Qué cuenta como incrustada

El extractor cuenta las filas de `pdfimages -list` de tipo `image` y `stencil` (una imagen de un bit que se
pinta sola, con un color: un logo o un escaneo en blanco y negro). Las de tipo `smask` o `mask` son la
transparencia o la máscara de otra imagen y no se cuentan aparte. La foto de `con_foto.pdf`
es opaca para que la lista tenga exactamente una fila.

## Cómo se hicieron (2026-12-11, en la Mac)

Con Chrome headless (Skia/PDF m158), como los PDF CID del arnés, desde tres HTML que no se versionan:

1. Un guion de Python (solo biblioteca estándar) escribe la foto como PNG RGB de 320×200 (ondas de color
   calculadas con `sin` y `cos`, sin canal alfa) y `sips -s format jpeg -s formatOptions 70` la pasa a JPEG.
2. El mismo guion escribe los tres HTML: márgenes de 2 cm, Helvetica de 13 pt, fondo blanco y texto negro.
   La foto va en `con_foto.html` como `<img src="data:image/jpeg;base64,…">`. La fórmula es texto con una
   raya de fracción hecha con `border-bottom`, y la tabla lleva `border: 1px solid #000`: sin degradados,
   sombras ni opacidad, para que Chrome no rasterice nada.
3. Cada HTML se imprime a PDF:

   ```sh
   CHROME="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
   "$CHROME" --headless --disable-gpu --no-pdf-header-footer --print-to-pdf="$PWD/con_foto.pdf" "file://$PWD/con_foto.html"
   ```

4. Se comprueba con `pdfimages -list` (la tabla de arriba), `pdfinfo` (una página) y `pdffonts` (fuentes CID
   Identity-H, que el extractor lee).

Los PDF ya versionados **no se regeneran** salvo necesidad: al reexportar, Chrome cambia bytes y el conteo
de palabras podría moverse.
