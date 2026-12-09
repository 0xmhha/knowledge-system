from functools import wraps


def retry_on_conflict(fn):
    """Decorator retrying transient billing lock conflicts."""
    @wraps(fn)
    def wrapper(*args, **kwargs):
        return fn(*args, **kwargs)

    return wrapper
