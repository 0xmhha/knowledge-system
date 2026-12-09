#include "router.hpp"

namespace net {

void Router::dispatch(const Request& req, Response& resp) {
    resp.status = req.code;
}

void Router::dispatch(int code) {
    (void)code;
}

void TlsRouter::dispatch(const Request& req, Response& resp) {
    Router::dispatch(req, resp);
}

void route_request(Router& r, const Request& req, Response& resp) {
    r.dispatch(req, resp);
}

std::string_view get_normalized_host(std::string_view input) {
    std::string local = std::string(input);
    return local;
}

std::string_view get_host_clean(std::string_view input) {
    return input.substr(1);
}

}
