package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	// Importar certificados para que la verificación de firmas funcione
	_ "github.com/traconiq/tachoparser/internal/pkg/certificates"
)

// findLocalSampleTGD busca un archivo TGD de prueba local fuera del repositorio
// público usando EUROTACHO_TEST_TGD_DIR (p. ej. validation/private/...).
// Si la variable no está definida, el test hace Skip limpiamente en CI público.
func findLocalSampleTGD(t *testing.T, prefix string) []byte {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv("EUROTACHO_TEST_TGD_DIR"))
	if dir == "" {
		t.Skip("EUROTACHO_TEST_TGD_DIR no configurado: los tests con TGD reales solo se ejecutan en local privado")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Skipf("no se pudo leer EUROTACHO_TEST_TGD_DIR (%s): %v", dir, err)
	}
	var matches []string
	upperPrefix := strings.ToUpper(prefix)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		upper := strings.ToUpper(e.Name())
		if strings.HasPrefix(upper, upperPrefix) && strings.HasSuffix(upper, ".TGD") {
			matches = append(matches, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		t.Skipf("ningún archivo %s*.TGD encontrado en %s", prefix, dir)
	}
	data, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("error leyendo muestra local %s: %v", matches[0], err)
	}
	return data
}

func TestParseDriverCard(t *testing.T) {
	data := findLocalSampleTGD(t, "C_")

	req := httptest.NewRequest(http.MethodPost, "/parse", bytes.NewReader(data))
	rec := httptest.NewRecorder()

	HandleParse(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("esperaba HTTP 200, obtuve %d: %s", rec.Code, rec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("error decodificando respuesta JSON: %v", err)
	}

	if resp.FileType != "driver_card" {
		t.Errorf("esperaba file_type \"driver_card\", obtuve %q", resp.FileType)
	}

	if resp.SignatureVerification.Status != "valid" {
		t.Errorf("esperaba signature_verification.status \"valid\", obtuve %q", resp.SignatureVerification.Status)
	}

	if resp.ParserVersion != ParserVersion {
		t.Errorf("esperaba parser_version %q, obtuve %q", ParserVersion, resp.ParserVersion)
	}
}

func TestParseVehicleUnit(t *testing.T) {
	data := findLocalSampleTGD(t, "V_")

	req := httptest.NewRequest(http.MethodPost, "/parse", bytes.NewReader(data))
	rec := httptest.NewRecorder()

	HandleParse(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("esperaba HTTP 200, obtuve %d: %s", rec.Code, rec.Body.String())
	}

	var resp ParseResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("error decodificando respuesta JSON: %v", err)
	}

	if resp.FileType != "vehicle_unit" {
		t.Errorf("esperaba file_type \"vehicle_unit\", obtuve %q", resp.FileType)
	}

	if resp.SignatureVerification.Status != "valid" {
		t.Errorf("esperaba signature_verification.status \"valid\", obtuve %q", resp.SignatureVerification.Status)
	}
}

func TestParseEmptyBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/parse", bytes.NewReader([]byte{}))
	rec := httptest.NewRecorder()

	HandleParse(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("esperaba HTTP 400, obtuve %d: %s", rec.Code, rec.Body.String())
	}

	var resp ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("error decodificando respuesta de error: %v", err)
	}

	if resp.Error != "empty_body" {
		t.Errorf("esperaba error \"empty_body\", obtuve %q", resp.Error)
	}
}

// El limite debe estar alineado con el resto de la cadena (10 MB). Cuando valia
// 512 KB, un VU con velocidad detallada se rechazaba aqui aunque el frontend y
// la Edge Function ya lo hubieran aceptado.
func TestParseCuerpoDemasiadoGrande(t *testing.T) {
	grande := make([]byte, maxBodySize+1024)

	req := httptest.NewRequest(http.MethodPost, "/parse", bytes.NewReader(grande))
	rec := httptest.NewRecorder()

	HandleParse(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("esperaba HTTP 413, obtuve %d: %s", rec.Code, rec.Body.String())
	}

	var resp ErrorResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("error decodificando respuesta de error: %v", err)
	}
	if resp.Error != "body_too_large" {
		t.Errorf("esperaba error \"body_too_large\", obtuve %q", resp.Error)
	}
}

// Un archivo por debajo del limite nuevo pero por encima del viejo debe pasar
// del control de tamano (llegara al parseo y fallara alli, que es otro asunto).
func TestParseAceptaPorEncimaDelLimiteAntiguo(t *testing.T) {
	data := make([]byte, 900*1024) // 900 KB: antes se rechazaba por tamano
	data[0] = 0x76                 // cabecera de VU

	req := httptest.NewRequest(http.MethodPost, "/parse", bytes.NewReader(data))
	rec := httptest.NewRecorder()

	HandleParse(rec, req)

	if rec.Code == http.StatusRequestEntityTooLarge {
		t.Fatal("900 KB no debe rechazarse por tamano con el limite de 10 MB")
	}
}

func TestHealth(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	HandleHealth(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("esperaba HTTP 200, obtuve %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("error decodificando respuesta JSON: %v", err)
	}

	if resp["status"] != "ok" {
		t.Errorf("esperaba status \"ok\", obtuve %q", resp["status"])
	}

	if resp["parser_version"] != ParserVersion {
		t.Errorf("esperaba parser_version %q, obtuve %q", ParserVersion, resp["parser_version"])
	}
}

func TestDetectVUGeneration(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"gen2v2 DownloadInterfaceVersion 01 01", []byte{0x76, 0x00, 0x01, 0x01}, "gen2v2"},
		{"gen2 DownloadInterfaceVersion 01 00", []byte{0x76, 0x00, 0x01, 0x00}, "gen2"},
		{"0x76 0x00 sin payload valido no cae en gen1", []byte{0x76, 0x00}, "unknown"},
		{"0x76 0x00 0x01 0xFF version desconocida no se acepta como gen2v2", []byte{0x76, 0x00, 0x01, 0xFF}, "unknown"},
		{"0x76 0x00 seguido de TREP gen2v2", []byte{0x76, 0x00, 0x00, 0x00, 0x76, 0x31}, "gen2v2"},
		{"0x76 0x00 repetido iterativo no desborda pila", bytes.Repeat([]byte{0x76, 0x00, 0x00, 0x00}, 5000), "unknown"},
		{"TREP gen2v2 0x31", []byte{0x76, 0x31}, "gen2v2"},
		{"TREP gen2 0x21", []byte{0x76, 0x21}, "gen2"},
		{"TREP gen1 0x01", []byte{0x76, 0x01}, "gen1"},
		{"TREP desconocido no cae en gen1", []byte{0x76, 0x10}, "unknown"},
		{"cabecera no VU", []byte{0x05, 0x01}, "unknown"},
	}
	for _, tc := range cases {
		if got := detectVUGeneration(tc.data); got != tc.want {
			t.Errorf("%s: detectVUGeneration(% x) = %q, esperaba %q", tc.name, tc.data, got, tc.want)
		}
	}
}

func makeCardTLV(fid uint16, appendix byte, payload []byte) []byte {
	out := make([]byte, 5+len(payload))
	out[0] = byte(fid >> 8)
	out[1] = byte(fid)
	out[2] = appendix
	out[3] = byte(len(payload) >> 8)
	out[4] = byte(len(payload))
	copy(out[5:], payload)
	return out
}

func TestDetectCardGeneration(t *testing.T) {
	// Caso negativo crítico (A-02): tarjeta Gen1 cuya firma RSA de 128 bytes
	// contiene bytes 0x02 dentro de los primeros 200 bytes NO debe etiquetarse como gen2.
	gen1With02InSig := append(
		makeCardTLV(0x0002, 0x00, []byte{0x02, 0x02, 0x02, 0x02}),
		makeCardTLV(0x0501, 0x01, bytes.Repeat([]byte{0x02}, 128))...,
	)

	// Tarjeta Gen2 cuya primera etiqueta Gen2 aparece DESPUÉS del byte 200
	// (precedida por bloques Gen1 de compatibilidad hacia atrás).
	gen2After200 := append(
		makeCardTLV(0x0002, 0x00, bytes.Repeat([]byte{0xAA}, 250)),
		makeCardTLV(0x0501, 0x02, []byte{0x01, 0x01, 0x00, 0x00})..., // CardStructureVersion 01 00 = gen2
	)

	// Tarjeta Gen2v2 detectada por CardStructureVersion [0x01, 0x01] en 0x050102.
	gen2v2ByVersion := append(
		makeCardTLV(0x0002, 0x00, bytes.Repeat([]byte{0x00}, 25)),
		makeCardTLV(0x0501, 0x02, []byte{0x01, 0x01, 0x01, 0x00})...,
	)

	// Tarjeta Gen2v2 detectada por tag exclusivo Border_Crossings (0x052802).
	gen2v2ByTag := append(
		makeCardTLV(0x0501, 0x02, []byte{0x01, 0x01, 0x00, 0x00}),
		makeCardTLV(0x0528, 0x02, []byte{0x00, 0x00})...,
	)

	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"gen1 con bytes 0x02 en payload y firma dentro de primeros 200B", gen1With02InSig, "gen1"},
		{"gen2 con primer tag 0x02 despues del byte 200", gen2After200, "gen2"},
		{"gen2v2 por CardStructureVersion 01 01", gen2v2ByVersion, "gen2v2"},
		{"gen2v2 por tag exclusivo 0x052802", gen2v2ByTag, "gen2v2"},
		{"bloque vacio 0528020000 no acredita gen2v2", makeCardTLV(0x0528, 0x02, []byte{}), "unknown"},
		{"CardStructureVersion futura 01 FF no se marca gen2v2", makeCardTLV(0x0501, 0x02, []byte{0x01, 0x01, 0xFF, 0x00}), "gen2"},
		{"prefijo gen1 valido seguido de bloque gen2 truncado conserva gen1", append(makeCardTLV(0x0002, 0x00, []byte{0x01, 0x02}), 0x05, 0x01, 0x02, 0x00, 0x10, 0xAA), "gen1"},
		{"buffer vacio devuelve unknown", []byte{}, "unknown"},
		{"buffer truncado devuelve unknown", []byte{0x05, 0x01, 0x00, 0x00, 0x10, 0xAA}, "unknown"},
		{"appendix invalido devuelve unknown", []byte{0x05, 0x01, 0x99, 0x00, 0x01, 0x00}, "unknown"},
	}

	for _, tc := range cases {
		if got := detectCardGeneration(tc.data); got != tc.want {
			t.Errorf("%s: detectCardGeneration = %q, esperaba %q", tc.name, got, tc.want)
		}
	}
}
