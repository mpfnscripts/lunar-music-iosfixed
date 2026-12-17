# Draws the moon icon and wraps it as a Windows resource object (.syso) that Go links into the exe.
import struct, io
from PIL import Image, ImageDraw, ImageFilter
S=1024
im=Image.new("RGBA",(S,S),(0,0,0,0)); d=ImageDraw.Draw(im)
d.ellipse((24,24,S-24,S-24),fill=(10,15,38,255))
glow=Image.new("RGBA",(S,S),(0,0,0,0)); g=ImageDraw.Draw(glow); g.ellipse((210,210,S-210,S-210),fill=(150,170,255,150))
glow=glow.filter(ImageFilter.GaussianBlur(70)); im=Image.alpha_composite(im,glow)
moon=Image.new("L",(S,S),0); m=ImageDraw.Draw(moon); m.ellipse((230,230,S-230,S-230),fill=255); m.ellipse((400,150,S-40,S-310),fill=0)
moon=moon.filter(ImageFilter.GaussianBlur(3))
im=Image.composite(Image.new("RGBA",(S,S),(238,242,255,255)),im,moon)
mask=Image.new("L",(S,S),0); ImageDraw.Draw(mask).ellipse((24,24,S-24,S-24),fill=255); im.putalpha(mask.filter(ImageFilter.GaussianBlur(2)))
im.save("icon.png"); im.save("LunarMusic.ico",sizes=[(256,256),(64,64),(48,48),(32,32),(16,16)])

ico=open("LunarMusic.ico","rb").read()
_,_,n=struct.unpack_from("<HHH",ico,0)
imgs=[];grp=struct.pack("<HHH",0,1,n)
for i in range(n):
    w,h,c,r,pl,bc,size,off=struct.unpack_from("<BBBBHHII",ico,6+16*i)
    imgs.append(ico[off:off+size]); grp+=struct.pack("<BBBBHHIH",w,h,c,r,pl,bc,size,i+1)
# resource tree: type -> id -> language -> data
# Version details shown in the file's Properties, and a standard application manifest.
def blk(key, value=b"", vtype=0, vlen=None, kids=()):
    k=key.encode("utf-16-le")+b"\0\0"
    body=struct.pack("<HHH",0,len(value) if vlen is None else vlen,vtype)+k
    body+=b"\0"*(-len(body)%4)+value
    for c in kids: body+=b"\0"*(-len(body)%4)+c
    return struct.pack("<H",len(body))+body[2:]
def sv(name,text): return blk(name,(text+"\0").encode("utf-16-le"),1,len(text)+1)
VER=(3,0,0,0)
fixed=struct.pack("<IIIIIIIIIIIII",0xFEEF04BD,0x00010000,(VER[0]<<16)|VER[1],(VER[2]<<16)|VER[3],(VER[0]<<16)|VER[1],(VER[2]<<16)|VER[3],0x3F,0,0x00040004,1,0,0,0)
strings=[sv("CompanyName","Lunar Music"),sv("FileDescription","Lunar Music"),sv("FileVersion","3.0.0.0"),sv("InternalName","Lunar Music"),
         sv("LegalCopyright","Personal project"),sv("OriginalFilename","Lunar Music.exe"),sv("ProductName","Lunar Music"),sv("ProductVersion","3.0")]
version=blk("VS_VERSION_INFO",fixed,0,kids=[blk("StringFileInfo",vtype=1,kids=[blk("040904B0",vtype=1,kids=strings)]),
                                           blk("VarFileInfo",vtype=1,kids=[blk("Translation",struct.pack("<HH",0x0409,0x04B0),0)])])
manifest=b"""<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <assemblyIdentity type="win32" name="LunarMusic.Player" version="1.8.0.0" processorArchitecture="amd64"/>
  <description>Lunar Music</description>
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3"><security><requestedPrivileges>
    <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
  </requestedPrivileges></security></trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1"><application>
    <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
  </application></compatibility>
</assembly>
"""
res=[(3,[(i+1,b) for i,b in enumerate(imgs)]),(14,[(1,grp)]),(16,[(1,version)])]   # manifest left out: a bad one can stop the app starting, and it cannot be tested here
def d_hdr(k): return struct.pack("<IIHHHH",0,0,0,0,0,k)
nleaf=sum(len(x[1]) for x in res)
root_sz=16+8*len(res); type_sz=sum(16+8*len(x[1]) for x in res); lang_sz=nleaf*24; dent_sz=nleaf*16
o_type=root_sz; o_lang=o_type+type_sz; o_dent=o_lang+lang_sz; o_data=o_dent+dent_sz
root=d_hdr(len(res)); types=b""; langs=b""; dents=b""; data=b""; relocs=[]
to=o_type; lo=o_lang; do=o_dent
for t,items in res:
    root+=struct.pack("<II",t,0x80000000|to); types+=d_hdr(len(items)); to+=16+8*len(items)
    for rid,blob in items:
        types+=struct.pack("<II",rid,0x80000000|lo); langs+=d_hdr(1)+struct.pack("<II",0x409,do); lo+=24
        relocs.append(do); dents+=struct.pack("<IIII",o_data+len(data),len(blob),0,0); do+=16
        data+=blob+b"\0"*(-len(blob)%8)
sec=root+types+langs+dents+data
assert len(root)==root_sz and len(types)==type_sz
praw=20+40; prel=praw+len(sec); psym=prel+10*len(relocs)
out=struct.pack("<HHIIIHH",0x8664,1,0,psym,1,0,0)
out+=struct.pack("<8sIIIIIIHHI",b".rsrc",0,0,len(sec),praw,prel,0,len(relocs),0,0x40000040)
out+=sec+b"".join(struct.pack("<IIH",r,0,3) for r in relocs)
out+=struct.pack("<8sIhHBB",b".rsrc",0,1,0,3,0)+struct.pack("<I",4)
open("rsrc_windows_amd64.syso","wb").write(out)
