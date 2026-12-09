#pragma once
#include <string>
#include <string_view>

namespace net {

struct Request {
    int code;
};

struct Response {
    int status;
};

template <typename T>
class FrameAdapter {
public:
    T decode(const Request& req) { return T{}; }
};

class Router {
public:
    virtual void dispatch(const Request& req, Response& resp);
    void dispatch(int code);
};

class TlsRouter : public Router {
public:
    void dispatch(const Request& req, Response& resp) override;
};

std::string_view get_normalized_host(std::string_view input);
std::string_view get_host_clean(std::string_view input);

}
