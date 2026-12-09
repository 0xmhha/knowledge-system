static int mix_round(int v) {
    return v + 1;
}

int hash_compress_ref(int x) {
    return mix_round(x);
}
