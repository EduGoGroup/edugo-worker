package ollama

import "github.com/EduGoGroup/edugo-worker/internal/llm"

// Topes de tokens de salida (options.num_predict) por tipo de llamada en Ollama,
// calibrados con la corrida A en K4 (20261206T150531Z-bank-gemma4-e4b.json y
// 20261206T155635Z-material-gemma4-e4b.json, gemma4:e4b, contexto 4096).
// Regla enmendada (HU-MINT.1, R-101):
//
//	tope_regla   = max(256, ceil(2 * max_eval_count_valido / 128) * 128)
//	techo_tiempo = (120 - 10 - max_prompt_eval_duration_s) * min_tps
//	tope         = min(tope_regla, floor(techo_tiempo / 128) * 128)
//
// GenerateAssessment y PrepareQuestion van sin tope (HU-MINT.1, decisiones 3 y 7).
const (
	// outputCapReview: corrida A K4 (bank), 102 válidas, máx 62 → tope_regla 256 (techo tiempo 824.2).
	outputCapReview = 256

	// outputCapPairJudge: corrida A K4 (bank+material), 46 válidas (6+40), máx 68 → tope_regla 256
	// (techo tiempo 879.3). Compartido con el juez de duplicadas del reduce.
	outputCapPairJudge = 256

	// outputCapCriterion: corrida A K4 (bank), 92 válidas, máx 70 → tope_regla 256 (techo tiempo 901.3).
	outputCapCriterion = 256

	// outputCapExtractIdeas: corrida A K4 (bank), 27 válidas, máx 57 → tope_regla 256 (techo tiempo 918.1).
	outputCapExtractIdeas = 256

	// outputCapRelevance: corrida A K4 (material), 39 válidas, máx 53 → tope_regla 256 (techo tiempo 846.0).
	outputCapRelevance = 256

	// outputCapDigestSummary: corrida A K4 (material), 14 válidas, máx 218 → tope_regla 512 (techo tiempo 1066.0).
	outputCapDigestSummary = 512

	// outputCapDigestIdeas: corrida A K4 (material), 14 válidas, máx 384 → tope_regla 768 (techo tiempo 1219.9).
	outputCapDigestIdeas = 768

	// outputCapProposeByType: cada una de las cinco llamadas de «preguntar» (HU-WORKER.5,
	// D4). Pide hasta 2 preguntas de un tipo (la abierta, 1), cuando la llamada única pedía
	// de 2 a 4 de cinco tipos y gastaba entre 474 y 710 tokens sanas. Sin medida propia
	// todavía: se confirma con el máximo medido en la corrida B de la HU.
	outputCapProposeByType = 512
)

var outputCapsByKind = map[llm.CallKind]int{
	llm.CallReviewAnswer:          outputCapReview,
	llm.CallJudgePair:             outputCapPairJudge,
	llm.CallCheckCriterion:        outputCapCriterion,
	llm.CallExtractIdeas:          outputCapExtractIdeas,
	llm.CallScoreRelevance:        outputCapRelevance,
	llm.CallDigestSummary:         outputCapDigestSummary,
	llm.CallDigestIdeas:           outputCapDigestIdeas,
	llm.CallProposeMultipleChoice: outputCapProposeByType,
	llm.CallProposeMultipleSelect: outputCapProposeByType,
	llm.CallProposeTrueFalse:      outputCapProposeByType,
	llm.CallProposeShortAnswer:    outputCapProposeByType,
	llm.CallProposeOpenEnded:      outputCapProposeByType,
}

// outputCapFor devuelve el tope de tokens de salida para kind, o nil si esa llamada va
// sin tope (GenerateAssessment y PrepareQuestion).
func outputCapFor(kind llm.CallKind) *int {
	limit, ok := outputCapsByKind[kind]
	if !ok {
		return nil
	}
	return &limit
}
