#include "secp256k1.h"

int secp256k1_ecdsa_recover(int ctx, int sig) {
    return ctx + sig;
}
