# A ComfyUI custom node used only by the integration tests. It waits for a
# while and stops early when the server interrupts it, so the tests can catch
# a prompt while it runs or while it waits in the queue. Copy it into
# ComfyUI's custom_nodes folder.
import time

import comfy.model_management


class NoodlewokSleep:
    @classmethod
    def INPUT_TYPES(cls):
        return {
            "required": {
                "seconds": ("FLOAT", {"default": 1.0, "min": 0.0, "max": 3600.0}),
                # Change it to get a fresh run instead of a cached one.
                "seed": ("INT", {"default": 0, "min": 0, "max": 2**31 - 1}),
            }
        }

    RETURN_TYPES = ("INT",)
    FUNCTION = "run"
    CATEGORY = "testing"
    OUTPUT_NODE = True

    def run(self, seconds, seed):
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            comfy.model_management.throw_exception_if_processing_interrupted()
            time.sleep(0.05)
        return (seed,)


NODE_CLASS_MAPPINGS = {"NoodlewokSleep": NoodlewokSleep}
NODE_DISPLAY_NAME_MAPPINGS = {"NoodlewokSleep": "Noodlewok Sleep (tests)"}
