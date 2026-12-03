package com.acme.vault;

import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;

public class VaultManager {
    private final HttpClient httpClient = HttpClient.newHttpClient();
    private final Object lock = new Object();
    private String lastSnapshot = "";

    public synchronized String syncRemote(String endpoint) throws Exception {
        HttpRequest req = HttpRequest.newBuilder(URI.create(endpoint)).GET().build();
        HttpResponse<String> resp = httpClient.send(req, HttpResponse.BodyHandlers.ofString());
        lastSnapshot = resp.body();
        return lastSnapshot;
    }

    public String syncRemoteSafe(String endpoint) throws Exception {
        HttpRequest req = HttpRequest.newBuilder(URI.create(endpoint)).GET().build();
        String body = httpClient.send(req, HttpResponse.BodyHandlers.ofString()).body();
        synchronized (lock) {
            lastSnapshot = body;
            return lastSnapshot;
        }
    }
}
