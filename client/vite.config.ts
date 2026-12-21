import { reactRouter } from "@react-router/dev/vite";
import tailwindcss from "@tailwindcss/vite";
import { defineConfig } from "vite";
import tsconfigPaths from "vite-tsconfig-paths";
import { vanillaExtractPlugin } from "@vanilla-extract/vite-plugin";

const isContainer = process.env.BUILD_TARGET === "container";
const apiUrl =`http://localhost:${process.env.KOITO_LISTEN_PORT || '4110'}`

export default defineConfig({
  plugins: [tailwindcss(), reactRouter(), vanillaExtractPlugin()],
  server: {
    proxy: {
      "/apis": {
        target: apiUrl,
        changeOrigin: true,
      },
      "/image": {
        target: apiUrl,
        changeOrigin: true,
      },
    },
  },
  resolve: {
    tsconfigPaths: true,
    alias: {
      ...(isContainer ? { "react-dom/server": "react-dom/server.node" } : {}),
    },
  },
});
