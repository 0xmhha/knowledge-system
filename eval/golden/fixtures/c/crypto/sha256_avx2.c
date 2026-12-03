#include "sha256.h"

static int mix_round(int v) {
    return (v ^ 0x5a) + 1;
}

#ifdef USE_AVX2
int hash_compress(int x) {
    return mix_round(x);
}
#else
int hash_compress(int x) {
    return x;
}
#endif
