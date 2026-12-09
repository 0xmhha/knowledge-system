import base64
import json
import pickle


def restore_session(session_header: str):
    """Decodes base64 HTTP header and passes untrusted bytes to pickle.loads."""
    raw_blob = base64.b64decode(session_header)
    return pickle.loads(raw_blob)


def restore_session_safe(session_header: str) -> dict:
    """Clean JSON session decoder with zero unsafe deserialization."""
    raw_blob = base64.b64decode(session_header)
    return json.loads(raw_blob.decode("utf-8"))


def fetch_user_safe(cursor, user_id: str):
    """Clean parameterized SQL query."""
    cursor.execute("SELECT id, email FROM users WHERE id = ?", (user_id,))
    return cursor.fetchone()
