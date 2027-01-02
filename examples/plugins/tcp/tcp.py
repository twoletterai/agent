"""Example connection plugin: plain TCP, one JSON-RPC message per line.

For each client it opens a WebSocket to the agent and copies messages both
ways. The client logs in to the agent through it, with auth.login.
"""
import asyncio
import json
import os
import sys
import threading

from websockets.asyncio.client import connect
from websockets.exceptions import ConnectionClosed

MAX_LINE = 1024 * 1024  # the agent's own limit


async def to_agent(reader, agent):
    while line := await reader.readline():
        await agent.send(line.decode())


async def to_client(agent, writer):
    async for message in agent:
        writer.write(message.encode() + b"\n")
        await writer.drain()


async def handle(reader, writer):
    try:
        # The agent's messages can be large; it is trusted, so no limit.
        async with connect(os.environ["AGENT_URL"], max_size=None) as agent:
            tasks = [asyncio.create_task(to_agent(reader, agent)),
                     asyncio.create_task(to_client(agent, writer))]
            done, pending = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
            for task in pending:
                task.cancel()
            for task in done:
                task.result()
    except (OSError, ValueError, ConnectionClosed) as err:
        print(f"connection ended: {err}", file=sys.stderr, flush=True)
    finally:
        writer.close()


def exit_with_agent():
    sys.stdin.buffer.read()  # returns when the agent stops
    os._exit(0)


async def main():
    settings = json.loads(os.environ["PLUGIN_SETTINGS"])
    host, port = settings.get("host", "127.0.0.1"), settings.get("port", 7701)
    server = await asyncio.start_server(handle, host, port, limit=MAX_LINE)
    print(f"listening on {host}:{port}", file=sys.stderr, flush=True)
    await server.serve_forever()


threading.Thread(target=exit_with_agent, daemon=True).start()
asyncio.run(main())
