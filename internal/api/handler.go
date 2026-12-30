package api

import (
	"encoding/binary"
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

// detectCardGeneration detecta la generación de una tarjeta de conductor
// recorriendo estrictamente la estructura TLV del archivo (2 bytes FID +
// 1 byte tipo de generación/firma + 2 bytes longitud big-endian + payload),
// sin inspeccionar jamás bytes arbitrarios del contenido ni de firmas (A-02).
//
// Criterios Anexo 1B / 1C (Reg. 2016/799 y 2021/1228):
//   - "gen2v2": EF_Application_Identification Gen2 (0x0501, 0x02) con
//     CardStructureVersion == [0x01, 0x01], o presencia de tags TLV exclusivos
//     de Gen2v2 (0x0525..0x0529, 0x0530, 0x0540 con tipo 0x02/0x03).
//   - "gen2": presencia de al menos un bloque TLV con tipo 0x02 o 0x03.
//   - "gen1": únicamente bloques TLV con tipo 0x00 o 0x01.
//   - "unknown": sin bloques TLV válidos (nunca se fabrica "gen1" por defecto).
func detectCardGeneration(data []byte) string {
	var hasGen1, hasGen2, hasGen2v2 bool

	for pos := 0; pos+5 <= len(data); {
		fid := binary.BigEndian.Uint16(data[pos : pos+2])
		appendix := data[pos+2]
		length := int(binary.BigEndian.Uint16(data[pos+3 : pos+5]))

		if appendix > 0x03 {
			break
		}
		payloadStart := pos + 5
		if payloadStart+length > len(data) {
			break
		}
		payload := data[payloadStart : payloadStart+length]

		// Un bloque con longitud 0 no aporta evidencia estructural suficiente
		// para acreditar generación (Council R2 M3).
		if length > 0 {
			switch appendix {
			case 0x00, 0x01:
				hasGen1 = true
			case 0x02, 0x03:
				hasGen2 = true
				if appendix == 0x02 && fid == 0x0501 && length >= 3 && payload[1] == 0x01 && payload[2] == 0x01 {
					hasGen2v2 = true
				}
				switch fid {
				case 0x0525, 0x0526, 0x0527, 0x0528, 0x0529, 0x0530, 0x0540:
					hasGen2v2 = true
				}
			}
		}

		pos = payloadStart + length
	}

	switch {
	case hasGen2v2:
		return "gen2v2"
	case hasGen2:
		return "gen2"
	case hasGen1:
		return "gen1"
	default:
		return "unknown"
	}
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
