package secp256k1

/*
#include "secp256k1.h"
*/
import "C"

func RecoverPubkey(ctx, sig int) int {
	return int(C.secp256k1_ecdsa_recover(C.int(ctx), C.int(sig)))
}
