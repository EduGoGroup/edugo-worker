package llm

import (
	"fmt"
	"strings"

	"github.com/EduGoGroup/edugo-worker/internal/assessmentimport"
	"github.com/EduGoGroup/edugo-worker/internal/materialpipeline"
)

// «Preguntar» por tipo (HU-WORKER.5, ADR 0052): una inferencia por tipo de pregunta y
// trozo, con solo las reglas de ese tipo, y un consolidador en Go
// (materialpipeline.Consolidate). Cada llamada recibe lo mismo que la llamada única de
// antes: el tema y las ideas del trozo, nunca su texto.

// ProposeQuestionsInput es la entrada de UNA llamada de «preguntar»: las ideas y el
// tema del trozo y el único tipo de pregunta que se pide.
type ProposeQuestionsInput struct {
	// Artifacts son los artefactos de «leer» (ideas principales, secundarias y tema).
	Artifacts materialpipeline.ChunkArtifactsV1
	// QuestionType es el tipo pedido; uno de ProposeQuestionTypes.
	QuestionType string
	// Language del contenido (default "es").
	Language string
	// Temperature, si != nil, fuerza la temperatura solo en esta llamada (el jitter del
	// reintento por calidad). nil = la temperatura del proveedor.
	Temperature *float64
}

// proposeTypeSpec es lo que distingue el prompt (y el esquema) de un tipo.
type proposeTypeSpec struct {
	kind     CallKind
	label    string // cómo se nombra el tipo en el prompt
	max      int    // cuántas preguntas pide, como mucho
	shape    string // la forma de una candidata
	rules    []string
	example  string // un ejemplo de su forma, de un tema ajeno a los PDF del arnés
	options  bool   // lleva "options"
	multiple bool   // "correct_answer" es un arreglo
	answer   bool   // lleva "correct_answer"
}

// proposeQuestionTypes es el orden fijo de las cinco llamadas de un trozo (D1).
var proposeQuestionTypes = []string{
	assessmentimport.QuestionTypeMultipleChoice,
	assessmentimport.QuestionTypeMultipleSelect,
	assessmentimport.QuestionTypeTrueFalse,
	assessmentimport.QuestionTypeShortAnswer,
	assessmentimport.QuestionTypeOpenEnded,
}

// ProposeQuestionTypes devuelve los cinco tipos en el orden en que se piden.
func ProposeQuestionTypes() []string {
	return append([]string(nil), proposeQuestionTypes...)
}

// Los ejemplos van como JSON entero para que un test los pase por
// ValidateCandidatePayload: un ejemplo roto enseñaría a romper el contrato. El tema
// (instrumentos de cuerda) es ajeno a los casos del arnés, y el texto es distintivo a
// propósito: una candidata que lo copie se encuentra por igualdad.
const (
	proposeExampleMultipleChoice = `{"version":1,"question_type":"multiple_choice","question_text":"¿Qué instrumento de cuerda frotada tiene el registro más grave?","options":["Contrabajo","Violín","Viola","Violonchelo"],"correct_answer":"Contrabajo","explanation":"El contrabajo es el más grande y el más grave de la familia.","source_ideas":["El contrabajo es el instrumento más grave de la cuerda frotada"]}`
	proposeExampleMultipleSelect = `{"version":1,"question_type":"multiple_select","question_text":"¿Cuáles de estos instrumentos son de cuerda frotada?","options":["Violín","Trompeta","Viola","Tambor"],"correct_answer":["Violín","Viola"],"explanation":"El violín y la viola se tocan con arco.","source_ideas":["Los instrumentos de cuerda frotada son el violín, la viola, el violonchelo y el contrabajo"]}`
	proposeExampleTrueFalse      = `{"version":1,"question_type":"true_false","question_text":"El violonchelo se toca con arco.","correct_answer":"true","explanation":"El violonchelo es un instrumento de cuerda frotada.","source_ideas":["Los instrumentos de cuerda frotada se tocan con arco"]}`
	proposeExampleShortAnswer    = `{"version":1,"question_type":"short_answer","question_text":"¿Con qué objeto se frotan las cuerdas del violín?","correct_answer":"Con el arco","explanation":"El arco frota las cuerdas y las hace vibrar.","source_ideas":["Los instrumentos de cuerda frotada se tocan con arco"]}`
	proposeExampleOpenEnded      = `{"version":1,"question_type":"open_ended","question_text":"Explica por qué un violonchelo suena más grave que un violín.","explanation":"Debe mencionar: sus cuerdas son más largas y gruesas; una cuerda más larga y gruesa vibra más despacio.","source_ideas":["Las cuerdas largas y gruesas vibran más despacio y dan sonidos graves"]}`
)

var proposeSpecs = map[string]proposeTypeSpec{
	assessmentimport.QuestionTypeMultipleChoice: {
		kind: CallProposeMultipleChoice, label: "opción múltiple con UNA sola respuesta correcta", max: 2,
		shape:   `{"version":1,"question_type":"multiple_choice","question_text":"…","options":["…","…","…","…"],"correct_answer":"…","explanation":"…","source_ideas":["…"]}`,
		example: proposeExampleMultipleChoice, options: true, answer: true,
		rules: []string{
			"Pregunta por un dato, un nombre, una fecha o un concepto que esté en las ideas.",
			"\"options\": ARREGLO de 4 textos distintos. UNA sola es correcta; las otras tres son distractores plausibles pero inequívocamente incorrectos según las ideas.",
			"\"correct_answer\": UN string que COPIA EXACTAMENTE, carácter por carácter, el texto de la opción correcta. NUNCA letras (A, B, C), números ni índices, y NUNCA más de una respuesta.",
		},
	},
	assessmentimport.QuestionTypeMultipleSelect: {
		kind: CallProposeMultipleSelect, label: "selección múltiple con VARIAS respuestas correctas", max: 2,
		shape:   `{"version":1,"question_type":"multiple_select","question_text":"…","options":["…","…","…","…"],"correct_answer":["…","…"],"explanation":"…","source_ideas":["…"]}`,
		example: proposeExampleMultipleSelect, options: true, answer: true, multiple: true,
		rules: []string{
			"SOLO si una idea enumera 2 o más elementos de una misma lista: las opciones correctas salen de esa enumeración. Si ninguna idea enumera elementos, devuelve la lista vacía.",
			"\"options\": ARREGLO de 4 o 5 textos distintos: las correctas y al menos un distractor inequívocamente incorrecto según las ideas.",
			"\"correct_answer\": ARREGLO de 2 o más strings que COPIAN EXACTAMENTE, carácter por carácter, los textos de las opciones correctas. NUNCA letras (A, B, C), números ni índices.",
		},
	},
	assessmentimport.QuestionTypeTrueFalse: {
		kind: CallProposeTrueFalse, label: "verdadero o falso", max: 2,
		shape:   `{"version":1,"question_type":"true_false","question_text":"…","correct_answer":"true","explanation":"…","source_ideas":["…"]}`,
		example: proposeExampleTrueFalse, answer: true,
		rules: []string{
			"\"question_text\" es UNA afirmación que las ideas permiten confirmar o negar sin duda.",
			"\"correct_answer\": el string \"true\" si las ideas la confirman o \"false\" si la niegan. Una afirmación falsa cambia un dato de la idea por otro, sin trucos de redacción.",
			"OMITE \"options\".",
		},
	},
	assessmentimport.QuestionTypeShortAnswer: {
		kind: CallProposeShortAnswer, label: "respuesta corta", max: 2,
		shape:   `{"version":1,"question_type":"short_answer","question_text":"…","correct_answer":"…","explanation":"…","source_ideas":["…"]}`,
		example: proposeExampleShortAnswer, answer: true,
		rules: []string{
			"Pregunta por un dato que se responde con pocas palabras: un nombre, una fecha, una cifra o un término de las ideas.",
			"\"correct_answer\": UN string breve con la respuesta esperada, sacada de las ideas.",
			"OMITE \"options\".",
		},
	},
	assessmentimport.QuestionTypeOpenEnded: {
		kind: CallProposeOpenEnded, label: "pregunta abierta", max: 1,
		shape:   `{"version":1,"question_type":"open_ended","question_text":"…","explanation":"Debe mencionar: …","source_ideas":["…"]}`,
		example: proposeExampleOpenEnded,
		rules: []string{
			"Pide explicar una causa, un proceso, una comparación o una consecuencia que esté en las ideas.",
			"\"explanation\" es OBLIGATORIA: una rúbrica breve sacada de las ideas que empieza por «Debe mencionar:».",
			"OMITE \"options\" y \"correct_answer\".",
		},
	},
}

// ProposeCallKind devuelve el tipo de llamada de «preguntar» para un tipo de pregunta.
func ProposeCallKind(questionType string) (CallKind, bool) {
	spec, ok := proposeSpecs[questionType]
	return spec.kind, ok
}

// ProposeMaxQuestions es cuántas preguntas pide, como mucho, la llamada de un tipo.
func ProposeMaxQuestions(questionType string) int {
	return proposeSpecs[questionType].max
}

// BuildProposeQuestionsPrompt arma el prompt de UNA llamada de «preguntar»: solo las
// reglas del tipo pedido y un ejemplo de su forma, más las reglas comunes de toda
// pregunta (autocontenida, justa, solo de las ideas). Las reglas van delante y las ideas
// detrás, como en la llamada única (D9). Un tipo desconocido es un error de programación
// del que llama: devuelve el prompt vacío y lo detecta su test.
func BuildProposeQuestionsPrompt(in ProposeQuestionsInput) string {
	spec, ok := proposeSpecs[in.QuestionType]
	if !ok {
		return ""
	}
	lang := in.Language
	if lang == "" {
		lang = "es"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Eres un generador de preguntas de evaluación de UN solo tipo: %s (\"%s\"). A partir del TEMA y las IDEAS de un trozo de material propones preguntas de ese tipo. NO ves el texto original: trabajas SOLO con las ideas que se te dan.\n\n", spec.label, in.QuestionType)

	b.WriteString(prepOutputRule)
	b.WriteString("- Forma exacta: {\"candidates\":[" + spec.shape + "]}.\n")
	b.WriteString("- \"version\" es SIEMPRE 1: no es un contador ni un número de orden.\n")
	fmt.Fprintf(&b, "- \"question_type\" es SIEMPRE \"%s\".\n", in.QuestionType)
	if spec.max == 1 {
		b.WriteString("- Propón como MÁXIMO 1 pregunta.")
	} else {
		fmt.Fprintf(&b, "- Propón como MÁXIMO %d preguntas, sobre ideas DISTINTAS.", spec.max)
	}
	b.WriteString(" Si las ideas no dan para este tipo, responde {\"candidates\":[]}: la lista vacía es una respuesta válida.\n")
	for _, rule := range spec.rules {
		b.WriteString("- " + rule + "\n")
	}
	if in.QuestionType != assessmentimport.QuestionTypeOpenEnded {
		b.WriteString("- \"explanation\": 1 frase que justifica la respuesta.\n")
	}
	b.WriteString("- \"source_ideas\": de 1 a 3 IDEAS dadas, copiadas, que sustentan la pregunta.\n")
	b.WriteString("- Ejemplo de forma (no copies su contenido): " + spec.example + "\n")
	b.WriteString("- Redacta preguntas CLARAS y JUSTAS, sin pistas que delaten la respuesta y sin ambigüedad.\n")
	b.WriteString("- Genera preguntas SOLO a partir de las ideas dadas: no introduzcas hechos que no estén en ellas.\n")
	// Autocontenido (deuda 043): el alumno no comparte el contexto de este prompt.
	b.WriteString("- Cada enunciado debe ser AUTOCONTENIDO: el alumno NO ve estas ideas ni ningún texto. PROHIBIDO escribir «según el texto», «según las ideas», «el material», «lo visto» o similares; si la pregunta necesita un dato, el dato va DENTRO del enunciado.\n\n")

	b.WriteString(prepAntiInjection)
	b.WriteString("\n")

	fmt.Fprintf(&b, "IDIOMA del contenido: %q.\n\n", lang)
	b.WriteString("TEMA DEL TROZO:\n" + strings.TrimSpace(in.Artifacts.ChunkTopic) + "\n\n")
	b.WriteString("IDEAS PRINCIPALES:\n")
	for _, idea := range in.Artifacts.MainIdeas {
		if s := strings.TrimSpace(idea); s != "" {
			b.WriteString("- " + s + "\n")
		}
	}
	if len(in.Artifacts.SecondaryIdeas) > 0 {
		b.WriteString("\nIDEAS SECUNDARIAS:\n")
		for _, idea := range in.Artifacts.SecondaryIdeas {
			if s := strings.TrimSpace(idea); s != "" {
				b.WriteString("- " + s + "\n")
			}
		}
	}
	b.WriteString("\nResponde AHORA solo con el objeto JSON, empezando por {\"candidates\": y sin ninguna clave envolvente:\n")
	return b.String()
}
