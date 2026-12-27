package api

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/traconiq/tachoparser/pkg/decoder"
)

// ParserVersion vive en version.go: se resuelve del build, no es un literal.

// maxBodySize es el límite de tamaño del body (10 MB).
//
// Debe coincidir con MAX_TGD_BYTES del núcleo de ingesta y con el límite del
// frontend: la cadena entera declara 10 MB, y mientras esto valió 512 KB
// cualquier archivo mayor —un VU con velocidad detallada de varios días— se
// rechazaba aquí aunque el resto del sistema lo hubiera aceptado.
const maxBodySize = 10 * 1024 * 1024

// HandleHealth retorna el estado del servicio y la versión del parser
func HandleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status":         "ok",
		"parser_version": ParserVersion,
	})
}

// HandleParse parsea un archivo TGD (tarjeta o VU) enviado en el body
func HandleParse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "método no permitido", http.StatusMethodNotAllowed)
		return
	}

	// Limitar tamaño del body
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "El archivo excede el límite de 10 MB")
		return
	}

	if len(data) == 0 {
		writeError(w, http.StatusBadRequest, "empty_body", "El body está vacío")
		return
	}

	var (
		fileType      string
		generation    string
		sigStatus     string
		parseWarnings []string
		parsed        any
	)

	if data[0] == 0x76 {
		// Archivo de unidad de vehículo (VU)
		fileType = "vehicle_unit"
		generation = detectVUGeneration(data)

		var vu decoder.Vu
		var res *decoder.VerificationResult
		res, err = decoder.VerifyTV(data, &vu)
		if err != nil {
			writeError(w, http.StatusBadRequest, "parse_error", "Error parseando archivo VU: "+err.Error())
			return
		}
		sigStatus = res.Status()
		parseWarnings = res.Warnings
		parsed = vu
	} else {
		// Archivo de tarjeta de conductor
		fileType = "driver_card"
		generation = detectCardGeneration(data)

		var card decoder.Card
		var res *decoder.VerificationResult
		res, err = decoder.VerifyTLV(data, &card)
		if err != nil {
			writeError(w, http.StatusBadRequest, "parse_error", "Error parseando tarjeta: "+err.Error())
			return
		}
		sigStatus = res.Status()
		parseWarnings = res.Warnings
		parsed = card
	}

	resp := ParseResponse{
		ParserVersion:         ParserVersion,
		FileType:              fileType,
		Generation:            generation,
		SignatureVerification: SigResult{Status: sigStatus},
		ParseWarnings:         parseWarnings,
		Data:                  parsed,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// detectVUGeneration detecta la generación del formato de transferencia de un
// archivo VU por su cabecera 0x76 <TREP> (Anexo 1B / 1C).
// Iterativo (sin recursión, acotado) para evitar desbordamiento de pila ante
// cabeceras repetidas (Claude B4), y estricto en versiones DownloadInterfaceVersion
// (Codex M3-R4: solo [0x01, 0x01] = gen2v2 y [0x01, 0x00] = gen2).
func detectVUGeneration(data []byte) string {
	for offset := 0; offset+1 < len(data); {
		if data[offset] != 0x76 {
			return "unknown"
		}
		trep := data[offset+1]
		if trep == 0x00 {
			if offset+3 < len(data) && data[offset+2] == 0x01 {
				if data[offset+3] == 0x01 {
					return "gen2v2"
				}
				if data[offset+3] == 0x00 {
					return "gen2"
				}
			}
			// Versión no reconocida: avanzamos 4 bytes para inspeccionar si existe un
			// bloque 0x76 <TREP> posterior, o devolvemos "unknown".
			if offset+5 < len(data) && data[offset+4] == 0x76 {
				offset += 4
				continue
			}
			return "unknown"
		}
		switch {
		case trep >= 0x31 && trep <= 0x35:
			return "gen2v2"
		case trep >= 0x21 && trep <= 0x25:
			return "gen2"
		case trep >= 0x01 && trep <= 0x05:
			return "gen1"
		default:
			return "unknown"
		}
	}
	return "unknown"
}

// detectCardGeneration detecta la generación de tarjeta buscando tags gen2
// en los primeros 200 bytes (tercer byte del tag == 0x02)
func detectCardGeneration(data []byte) string {
	limit := 200
	if len(data) < limit {
		limit = len(data)
	}
	// Los tags de tarjeta tienen 3 bytes; si el tercero es 0x02 es gen2
	for i := 0; i+2 < limit; i++ {
		if data[i+2] == 0x02 {
			return "gen2"
		}
	}
	return "gen1"
}

// writeError envía una respuesta de error JSON
func writeError(w http.ResponseWriter, status int, errCode string, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(ErrorResponse{
		Error:   errCode,
		Message: message,
	})
}
