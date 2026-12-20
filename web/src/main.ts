import { createApp } from "vue";
import { installElementPlus } from "./lib/elementPlus";
import "./styles/global.css";
import "./styles/liquid-glass.css";
import "./styles/mobile.css";
import App from "./App.vue";
import { router } from "./router";
import { setupMathSupport } from "./lib/math";
import { setupDeviceDetection } from "./lib/device";
import { setupLiquidGlass } from "./lib/liquidGlass";

setupDeviceDetection();
setupLiquidGlass();
setupMathSupport();
createApp(App).use(router).use(installElementPlus).mount("#app");
