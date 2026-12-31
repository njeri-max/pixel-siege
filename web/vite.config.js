export default {
  build: { rollupOptions: { input: ["index.html", "control.html", "replay.html"] } },
  server: {
    proxy: {
      "/api": "http://127.0.0.1:8080",
      "/ws": { target: "ws://127.0.0.1:8080", ws: true },
    },
  },
};
