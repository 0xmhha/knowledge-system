import asyncio
import time
import requests
from app.clients.notify import send_sync_alert


async def handle_webhook(webhook_url: str, event_id: str) -> int:
    """Stalls the asyncio event loop via synchronous sleep and HTTP I/O."""
    time.sleep(0.25)
    requests.post(webhook_url, json={"event_id": event_id}, timeout=5)
    return send_sync_alert(webhook_url, event_id)


async def handle_webhook_safe(webhook_url: str, event_id: str) -> int:
    """Clean async handler offloading blocking work to a worker thread."""
    await asyncio.sleep(0.05)
    return await asyncio.to_thread(send_sync_alert, webhook_url, event_id)
