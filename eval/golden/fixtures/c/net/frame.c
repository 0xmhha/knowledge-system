#include <stdlib.h>
#include <string.h>
#include <pthread.h>

struct FrameCtx {
    pthread_mutex_t mu;
    int status;
};

int parse_frame(struct FrameCtx *ctx, int checksum_err) {
    char *buf = malloc(128);
    pthread_mutex_lock(&ctx->mu);
    if (checksum_err) {
        return -1;
    }
    free(buf);
    pthread_mutex_unlock(&ctx->mu);
    return 0;
cleanup:
    free(buf);
    pthread_mutex_unlock(&ctx->mu);
    return -1;
}

int parse_frame_clean(struct FrameCtx *ctx, int checksum_err) {
    char *buf = malloc(128);
    pthread_mutex_lock(&ctx->mu);
    if (checksum_err) {
        goto cleanup;
    }
    free(buf);
    pthread_mutex_unlock(&ctx->mu);
    return 0;
cleanup:
    free(buf);
    pthread_mutex_unlock(&ctx->mu);
    return -1;
}

struct Packet {
    const unsigned char *data;
    unsigned short len;
};

int decode_tlv(struct Packet *pkt) {
    unsigned char local_buf[256];
    memcpy(local_buf, pkt->data, pkt->len);
    return (int)local_buf[0];
}

int decode_tlv_clean(struct Packet *pkt) {
    unsigned char local_buf[256];
    if (pkt->len > sizeof(local_buf)) {
        return -1;
    }
    memcpy(local_buf, pkt->data, pkt->len);
    return (int)local_buf[0];
}
