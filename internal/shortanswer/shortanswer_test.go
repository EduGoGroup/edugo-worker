package shortanswer

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/EduGoGroup/edugo-worker/internal/llm"
)

// mockProvider is the test's pair judge: it counts the calls (to verify the lane's cost
// model) and answers according to the config: pairErr forces an error; alwaysCorrect
// always returns correct/1.0. Without config, the pair returns incorrect.
type mockProvider struct {
	alwaysCorrect bool
	pairCalls     int
	pairErr       error
	pairs         []llm.PairEquivalenceRequest // in the order they were asked
}

func (m *mockProvider) JudgePair(_ context.Context, req llm.PairEquivalenceRequest) (llm.ReviewResult, error) {
	m.pairCalls++
	m.pairs = append(m.pairs, req)
	if m.pairErr != nil {
		return llm.ReviewResult{}, m.pairErr
	}
	if m.alwaysCorrect {
		return llm.ReviewResult{Verdict: llm.VerdictCorrect, Score: 1.0}, nil
	}
	return llm.ReviewResult{Verdict: llm.VerdictIncorrect, Score: 0.0}, nil
}

// TestGrade_Caso1_TodoFuzzy_SinLlamadas es el ASSERT ESTRELLA del plan 045 F3: el Caso 1
// del research (redes sociales con dos typos + relleno de cortesía) se resuelve por la
// cascada exacto→fuzzy, SIN una sola llamada al modelo. "whastapp"≈"whatsapp" es una
// transposición (OSA dist 1, sim 0.875) e "instalgram"≈"instagram" una inserción (dist
// 1, sim 0.9); ambos superan el umbral 0.85. "el famoso" sobra y Lenient lo ignora.
func TestGrade_Caso1_TodoFuzzy_SinLlamadas(t *testing.T) {
	prov := &mockProvider{}
	in := GradeInput{
		QuestionText:  "Nombra tres redes sociales",
		StudentAnswer: "whastapp instalgram y el famoso facebook",
		Items:         []string{"facebook", "instagram", "whatsapp"},
		ItemsVerbatim: []string{"Facebook", "Instagram", "WhatsApp"},
	}
	res, err := Grade(context.Background(), prov, in)
	if err != nil {
		t.Fatalf("Grade error: %v", err)
	}
	if res.Verdict != llm.VerdictCorrect || res.Score != 1.0 {
		t.Fatalf("esperaba correct/1.0, hubo %s/%.2f", res.Verdict, res.Score)
	}
	if prov.pairCalls != 0 {
		t.Fatalf("esperaba 0 llamadas al provider (todo por fuzzy), hubo %d", prov.pairCalls)
	}
}

// TestGrade_TypoRescatadoPorFuzzy_SinLlamada documenta el cambio de comportamiento de la
// migración: antes "benezuela" (typo de "venezuela") escalaba a UNA llamada de par; con
// el escalón fuzzy nuevo (dist 1, sim 0.888 ≥ 0.85) se rescata determinista, sin LLM.
// Reemplaza al viejo TestGrade_TypoRescatadoPorUnPar (que esperaba 1 llamada).
func TestGrade_TypoRescatadoPorFuzzy_SinLlamada(t *testing.T) {
	prov := &mockProvider{}
	res, err := Grade(context.Background(), prov, grandColombia("ecuador, benezuela y colombia"))
	if err != nil {
		t.Fatalf("Grade error: %v", err)
	}
	if res.Verdict != llm.VerdictCorrect || res.Score != 1.0 {
		t.Fatalf("esperaba correct/1.0 (fuzzy rescata el typo), hubo %s/%.2f", res.Verdict, res.Score)
	}
	if prov.pairCalls != 0 {
		t.Fatalf("esperaba 0 llamadas (fuzzy, no LLM), hubo %d", prov.pairCalls)
	}
}

// TestGrade_FaltanteReal_SinCandidato_Incorrect: falta un ítem y el alumno no dejó
// ningún fragmento sobrante que ofrecer ⇒ incorrect sin gastar una llamada (no adivina).
func TestGrade_FaltanteReal_SinCandidato_Incorrect(t *testing.T) {
	prov := &mockProvider{}
	in := GradeInput{
		QuestionText:  "Nombra dos países de Sudamérica",
		StudentAnswer: "brasil",
		Items:         []string{"brasil", "argentina"},
		ItemsVerbatim: []string{"Brasil", "Argentina"},
	}
	res, err := Grade(context.Background(), prov, in)
	if err != nil {
		t.Fatalf("Grade error: %v", err)
	}
	if res.Verdict != llm.VerdictIncorrect || res.Score != 0.0 {
		t.Fatalf("esperaba incorrect/0.0, hubo %s/%.2f", res.Verdict, res.Score)
	}
	if prov.pairCalls != 0 {
		t.Fatalf("esperaba 0 llamadas (sin candidato sobrante), hubo %d", prov.pairCalls)
	}
}

// TestGrade_Escalado_UnaLlamada_Cubre: un ítem que el fuzzy NO cubre pero hay un
// candidato sobrante ⇒ exactamente UNA llamada al provider para ese ítem; si el fake
// dice correct, el ítem queda cubierto y el veredicto es correct.
func TestGrade_Escalado_UnaLlamada_Cubre(t *testing.T) {
	prov := &mockProvider{alwaysCorrect: true}
	in := GradeInput{
		QuestionText:  "¿Cuál es el país de los aztecas?",
		StudentAnswer: "pais azteca",
		Items:         []string{"mexico"},
		ItemsVerbatim: []string{"México"},
	}
	res, err := Grade(context.Background(), prov, in)
	if err != nil {
		t.Fatalf("Grade error: %v", err)
	}
	if res.Verdict != llm.VerdictCorrect || res.Score != 1.0 {
		t.Fatalf("esperaba correct/1.0 tras escalado, hubo %s/%.2f", res.Verdict, res.Score)
	}
	if prov.pairCalls != 1 {
		t.Fatalf("esperaba exactamente 1 llamada de par, hubo %d", prov.pairCalls)
	}
}

// TestGrade_ErrorProviderSePropaga: un error del provider en la fase de escalado se
// propaga (transitorio; el caller reintenta el intento).
func TestGrade_ErrorProviderSePropaga(t *testing.T) {
	prov := &mockProvider{pairErr: context.DeadlineExceeded}
	in := GradeInput{
		QuestionText:  "¿Cuál es el país de los aztecas?",
		StudentAnswer: "pais azteca",
		Items:         []string{"mexico"},
		ItemsVerbatim: []string{"México"},
	}
	_, err := Grade(context.Background(), prov, in)
	if err == nil {
		t.Fatal("esperaba que el error del provider se propagara")
	}
}

func grandColombia(student string) GradeInput {
	return GradeInput{
		QuestionText:  "¿Cuáles países formaron la Gran Colombia?",
		StudentAnswer: student,
		Items:         []string{"ecuador", "venezuela", "colombia"},
		ItemsVerbatim: []string{"Ecuador", "Venezuela", "Colombia"},
	}
}

// TestGrade_TodoDeterminista_SinLlamadas: la respuesta calza exacta (separada solo por
// espacios y conjunción) ⇒ correct sin llamadas.
func TestGrade_TodoDeterminista_SinLlamadas(t *testing.T) {
	prov := &mockProvider{}
	res, err := Grade(context.Background(), prov, grandColombia("Ecuador Venezuela y Colombia"))
	if err != nil {
		t.Fatalf("Grade error: %v", err)
	}
	if res.Verdict != llm.VerdictCorrect || res.Score != 1.0 {
		t.Fatalf("esperaba correct/1.0, hubo %s/%.2f", res.Verdict, res.Score)
	}
	if prov.pairCalls != 0 {
		t.Fatalf("esperaba 0 llamadas de par (todo determinista), hubo %d", prov.pairCalls)
	}
}

// A judge error stops grading: it is propagated wrapped and the following pairs are not
// requested (the retry belongs to the engine's judge_pair step, not to Grade).
func TestGrade_JudgeErrorStopsGrading(t *testing.T) {
	stop := errors.New("paso agotado")
	prov := &mockProvider{pairErr: stop}
	_, err := Grade(context.Background(), prov, grandColombia("Venezuela, Quito y Bogotá"))
	if !errors.Is(err, stop) || prov.pairCalls != 1 {
		t.Fatalf("se esperaba el error envuelto y una sola llamada: %v (%d)", err, prov.pairCalls)
	}
}

// Without an error, the same input requests two pairs (the test above cuts it at one).
func TestGrade_TwoPairsEscalated(t *testing.T) {
	prov := &mockProvider{}
	if _, err := Grade(context.Background(), prov, grandColombia("Venezuela, Quito y Bogotá")); err != nil {
		t.Fatal(err)
	}
	if prov.pairCalls != 2 {
		t.Fatalf("se esperaban 2 pares, hubo %d", prov.pairCalls)
	}
}

// The pairs are asked in the order of the items (the order of the calls the flow's steps
// receive): Ecuador before Colombia, each against its best leftover candidate.
func TestGrade_PairsInItemOrder(t *testing.T) {
	prov := &mockProvider{}
	if _, err := Grade(context.Background(), prov, grandColombia("Venezuela, Quito y Bogotá")); err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(prov.pairs))
	for i, p := range prov.pairs {
		got[i] = p.Expected + "~" + p.Candidate
	}
	if want := []string{"Ecuador~quito", "Colombia~bogota"}; !slices.Equal(got, want) {
		t.Fatalf("pares %v, se esperaban %v", got, want)
	}
}
