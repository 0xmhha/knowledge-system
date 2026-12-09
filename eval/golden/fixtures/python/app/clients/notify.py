import requests


def send_sync_alert(webhook_url: str, event_id: str) -> int:
    resp = requests.post(webhook_url, json={"event_id": event_id}, timeout=5)
    return resp.status_code
