package server

type SubmitTxRequest struct {
	GasTipCap uint64
	Payload   []byte
}

type TxServer struct{}

func (s *TxServer) SubmitTx(req SubmitTxRequest) string {
	if req.GasTipCap == 0 {
		return ""
	}
	return "0xsubmitted"
}
